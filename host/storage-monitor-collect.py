#!/usr/bin/env python3
"""storage-monitor host collector.

Runs as root on the storage host (a systemd service), gathers RAID, SMART,
capacity and system health, and POSTs the document to the storage-monitor
API's ingest port with a bearer token. The API pod never touches the host.

    storage-monitor-collect.py            loop: gather every GATHER_EVERY s,
                                          send the latest every SEND_EVERY s
    storage-monitor-collect.py --print    gather once, print, exit (no token)

Environment (see collector.env.example):
    STORAGE_MONITOR_URL         ingest URL, e.g. http://10.43.77.78:8081/api/ingest
    STORAGE_MONITOR_TOKEN_FILE  bearer token file (default /etc/storage-monitor/token)
    MOUNTS                      comma-separated "path=Label" (label optional)
    MD_DEVICE                   md array to report (default: the first md* found)
    GATHER_EVERY                seconds between gathers (default 300)
    SEND_EVERY                  seconds between sends (default 30)

Design notes:
  - Absolute paths for every binary. systemd gives a minimal PATH without
    /usr/sbin, where smartctl and mdadm live.
  - Never raises. A failed probe records an error in its own section and
    leaves the rest of the document intact.
  - Disks are matched by serial, never by letter: sda/sdb can swap on reboot.
  - Re-sending the last document often means a restarted API pod has data
    again within SEND_EVERY seconds. Its generated_at stays the gather time, so
    the dashboard still notices when gathering itself has stopped.
"""

import json
import os
import re
import signal
import subprocess
import sys
import threading
import time
import urllib.request

SCHEMA_VERSION = 2

SMARTCTL = "/usr/sbin/smartctl"
MDADM = "/usr/sbin/mdadm"
LSBLK = "/usr/bin/lsblk"
VCGENCMD = "/usr/bin/vcgencmd"
JOURNALCTL = "/usr/bin/journalctl"

SYS = "/sys"
PROC = "/proc"

# SMART attributes worth surfacing. 5/197/198 predict failure; 199 points at a
# cable or USB bridge rather than a dying drive, so it is reported separately.
FAILURE_ATTRS = {5: "reallocated_sectors", 197: "pending_sectors", 198: "offline_uncorrectable"}
LINK_ATTRS = {199: "crc_errors"}

# In lower case: count_lines compares them with lower-cased lines.
USB_EVENTS = (b"uas_eh", b"reset superspeed", b"usb disconnect")


def run(cmd, timeout=60):
    """Run a command, returning (ok, stdout, err). Never raises."""
    try:
        p = subprocess.run(cmd, capture_output=True, text=True, timeout=timeout)
        # smartctl's exit status is a bitmask and some bits are advisory.
        # Treat any output as usable and let the caller judge.
        if p.stdout.strip():
            return True, p.stdout, None
        if p.returncode != 0:
            return False, "", (p.stderr or "").strip() or f"exit {p.returncode}"
        return True, p.stdout, None
    except FileNotFoundError:
        return False, "", f"not found: {cmd[0]}"
    except subprocess.TimeoutExpired:
        return False, "", f"timeout after {timeout}s"
    except Exception as e:  # noqa: BLE001 - the collector must never die
        return False, "", str(e)


def count_lines(cmd, words, timeout):
    """How many lines of a command's output hold one of the words, in any case,
    or None if it can't tell. Reads as it goes: a week of kernel log can be
    larger than the memory this service may use."""
    timed_out = threading.Event()
    try:
        with subprocess.Popen(cmd, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL) as p:
            def expire():
                timed_out.set()
                p.kill()

            timer = threading.Timer(timeout, expire)
            timer.start()
            count, output = 0, False
            try:
                while lines := p.stdout.readlines(65536):
                    # Hits are rare, so look at the whole block first.
                    block = b"".join(lines).lower()
                    output = output or bool(block.strip())
                    if any(w in block for w in words):
                        count += sum(any(w in line.lower() for w in words) for line in lines)
                p.wait()
            finally:
                timer.cancel()
    except Exception:  # noqa: BLE001 - the collector must never die
        return None
    if timed_out.is_set() or (p.returncode != 0 and not output):
        return None
    return count


def read_file(path, default=None):
    try:
        with open(path) as f:
            return f.read().strip()
    except OSError:
        return default


# --- Settings ----------------------------------------------------------------

def parse_mounts(spec):
    """ "/=Boot, /mnt/vault=Vault, /mnt/x" -> [("/", "Boot"), ("/mnt/vault", "Vault"), ("/mnt/x", "")] """
    out = []
    for item in (spec or "").split(","):
        item = item.strip()
        if not item:
            continue
        path, _, label = item.partition("=")
        path = path.strip()
        if path.startswith("/"):
            out.append((path, label.strip()))
    return out


def find_md(name=""):
    """The md array to report: MD_DEVICE if set, else the first md* in sysfs."""
    if name:
        return name.removeprefix("/dev/")
    try:
        mds = sorted(d for d in os.listdir(f"{SYS}/block") if re.fullmatch(r"md\d+", d))
    except OSError:
        return ""
    return mds[0] if mds else ""


# --- Block devices -----------------------------------------------------------

def block_devices():
    """Map disk name -> {serial, size, parts}, skipping virtual devices (zram,
    loop, dm-, md), which report as disks but have no SMART data."""
    out = {}
    ok, raw, err = run([LSBLK, "-J", "-o", "NAME,SERIAL,SIZE,TYPE"])
    if not ok:
        return out, err
    try:
        for dev in json.loads(raw).get("blockdevices", []):
            name = dev.get("name", "")
            if dev.get("type") != "disk" or re.match(r"^(zram|loop|ram|dm-|md)\d*$", name):
                continue
            out[name] = {"serial": dev.get("serial") or "", "size": dev.get("size") or "",
                         "parts": {c.get("name") for c in dev.get("children") or [] if c.get("type") == "part"}}
    except (ValueError, KeyError, AttributeError) as e:
        return out, f"parse lsblk: {e}"
    return out, None


def parent_disk(dev, devices=None):
    """The disk a partition is on: from block_devices' answer if it is there,
    else by asking lsblk again."""
    for disk, d in (devices or {}).items():
        if os.path.basename(dev) in d["parts"]:
            return disk
    ok, raw, _ = run([LSBLK, "-no", "PKNAME", dev])
    return raw.strip().splitlines()[0].strip() if ok and raw.strip() else ""


def raid_member_disks(md, devices):
    """Member disks of the array, via sysfs slaves (partitions) and their
    parent disk, never by device letter."""
    slaves = f"{SYS}/block/{md}/slaves"
    if not md or not os.path.isdir(slaves):
        return set()
    return {d for d in (parent_disk(f"/dev/{p}", devices) for p in os.listdir(slaves)) if d}


def root_disk():
    """Name of the disk backing /, so the UI can label it."""
    try:
        st = os.stat("/")
        return parent_disk(f"/dev/block/{os.major(st.st_dev)}:{os.minor(st.st_dev)}")
    except OSError:
        return ""


# --- RAID ----------------------------------------------------------------------

def parse_mdadm_detail(raw):
    """The fields we use from `mdadm --detail`."""
    out = {}
    m = re.search(r"^\s*State\s*:\s*(.+?)\s*$", raw, re.M)
    out["state"] = m.group(1).strip() if m else "unknown"
    m = re.search(r"^\s*Raid Level\s*:\s*(\S+)", raw, re.M)
    out["level"] = m.group(1) if m else ""
    for key, pat in (
        ("raid_devices", r"Raid Devices\s*:\s*(\d+)"),
        ("active_devices", r"Active Devices\s*:\s*(\d+)"),
        ("working_devices", r"Working Devices\s*:\s*(\d+)"),
        ("failed_devices", r"Failed Devices\s*:\s*(\d+)"),
        ("spare_devices", r"Spare Devices\s*:\s*(\d+)"),
    ):
        mm = re.search(pat, raw)
        out[key] = int(mm.group(1)) if mm else None
    mm = re.search(r"UUID\s*:\s*([0-9a-f:]+)", raw)
    out["uuid"] = mm.group(1) if mm else None
    # Member table: "0  8  1  0  active sync  /dev/sda1"
    out["members"] = []
    for line in raw.splitlines():
        mm = re.match(r"^\s*(\d+)\s+\d+\s+\d+\s+(\d+|-)\s+(.+?)\s+(/dev/\S+)\s*$", line)
        if mm:
            out["members"].append({
                "number": int(mm.group(1)),
                "raid_device": int(mm.group(2)) if mm.group(2).isdigit() else -1,
                "state": mm.group(3).strip(),
                "device": mm.group(4),
                "healthy": "active sync" in mm.group(3),
            })
    return out


def raid_status(raid):
    """Three states, not a boolean: "syncing" is online but NOT yet redundant,
    so a second failure during it is fatal. Protected means "survives losing
    one drive right now"."""
    state = (raid.get("state") or "").lower()
    members = raid.get("members") or []
    members_ok = bool(members) and all(m.get("healthy") for m in members)
    syncing = raid.get("sync_action", "idle") not in ("idle", "unknown")
    if (raid.get("failed_devices") or 0) > 0 or (raid.get("degraded_count") or 0) > 0 or "degraded" in state:
        status = "degraded"
    elif syncing or raid.get("resync"):
        status = "syncing"
    elif state.startswith("clean") or state.startswith("active"):
        status = "clean" if members_ok else "unknown"
    else:
        status = "unknown"
    raid["status"] = status
    raid["protected"] = status == "clean"
    raid["healthy"] = status in ("clean", "syncing")
    return raid


def collect_raid(md, devices):
    raid = {"present": False, "error": None, "device": f"/dev/{md}" if md else ""}
    if not md or not os.path.exists(f"{SYS}/block/{md}"):
        raid["error"] = "no md array found"
        return raid
    raid["present"] = True

    def sysfs(name, cast=str, default=None):
        v = read_file(f"{SYS}/block/{md}/md/{name}")
        try:
            return cast(v) if v is not None else default
        except ValueError:
            return default

    raid["sync_action"] = sysfs("sync_action", default="unknown")
    raid["mismatch_cnt"] = sysfs("mismatch_cnt", int, -1)
    raid["degraded_count"] = sysfs("degraded", int, -1)

    # sync_completed is "<done> / <total>" in 512-byte sectors while a sync
    # runs, and "none" when idle.
    raid["resync"] = None
    sc = sysfs("sync_completed", default="none")
    if sc and "/" in sc:
        try:
            done, total = (int(x.strip()) for x in sc.split("/"))
            if total > 0:
                speed = sysfs("sync_speed", int, 0) or 0  # KB/s
                raid["resync"] = {
                    "percent": round(done * 100.0 / total, 2),
                    "done_bytes": done * 512,
                    "total_bytes": total * 512,
                    "speed_bytes_per_sec": speed * 1024,
                    "eta_seconds": int((total - done) // 2 / speed) if speed > 0 else None,
                }
        except ValueError:
            pass

    ok, raw, err = run([MDADM, "--detail", f"/dev/{md}"])
    if not ok:
        raid["error"] = f"mdadm: {err}"
        raid["state"] = "unknown"
        raid["members"] = []
    else:
        raid.update(parse_mdadm_detail(raw))
        for m in raid["members"]:
            m["disk"] = parent_disk(m["device"], devices)
            m["serial"] = devices.get(m["disk"], {}).get("serial", "")
    return raid_status(raid)


# --- SMART -----------------------------------------------------------------------

SMART_TYPES = ("sat", "sntjmicron", "usbjmicron", "auto")
_smart_type = {}  # (disk, serial) -> the type that gave health data last time


def smart_for(disk, serial=""):
    """SMART for one disk. USB bridges need an explicit device type; try the
    usual ones and keep the first that gives real health data. The one that
    worked last time goes first, which saves up to three runs per disk."""
    result = {"device": f"/dev/{disk}", "error": None}
    data, partial = None, None
    known = _smart_type.get((disk, serial))
    for dtype in sorted(SMART_TYPES, key=lambda t: t != known):
        ok, raw, err = run([SMARTCTL, "-j", "-d", dtype, "-a", f"/dev/{disk}"], timeout=90)
        if not ok or not raw.strip():
            result["error"] = err
            continue
        try:
            parsed = json.loads(raw)
        except ValueError as e:
            result["error"] = f"bad json: {e}"
            continue
        # A wrong -d type still returns JSON, just without identity fields.
        if not (parsed.get("model_name") or parsed.get("serial_number")):
            continue
        # Some bridges give identity but drop SMART status: keep looking, and
        # fall back to the partial answer only if nothing better turns up.
        if parsed.get("smart_status") is not None:
            data, result["device_type"], result["error"] = parsed, dtype, None
            _smart_type[disk, serial] = dtype
            break
        if partial is None:
            partial = (parsed, dtype)

    if data is None and partial is not None:
        (data, result["device_type"]), result["error"] = partial, None
        result["note"] = "bridge does not report SMART status"
    if data is None:
        result.update(error=result.get("error") or "no SMART data",
                      smart_available=False, health="unknown", healthy=False)
        return result
    result.update(parse_smart(data))
    return result


def parse_smart(data):
    """The fields the dashboard uses, from `smartctl -j -a` output."""
    r = {
        "model": data.get("model_name"),
        "serial": data.get("serial_number"),
        "firmware": data.get("firmware_version"),
        "capacity_bytes": (data.get("user_capacity") or {}).get("bytes"),
        "rotation_rate": data.get("rotation_rate"),
        "power_on_hours": (data.get("power_on_time") or {}).get("hours"),
        "power_cycles": data.get("power_cycle_count"),
    }
    # smart_status is absent when a USB bridge does not pass SMART through:
    # an enclosure limitation, not a failing drive.
    smart_status = data.get("smart_status")
    r["passed"] = (smart_status or {}).get("passed")
    r["smart_available"] = smart_status is not None

    attrs, flagged, link_flagged = {}, [], []
    temp_min = temp_max = None
    for a in (data.get("ata_smart_attributes") or {}).get("table", []):
        aid, raw = a.get("id"), a.get("raw") or {}
        raw_val = raw.get("value")
        # Attribute 194's numeric raw value packs min/max into high bytes; the
        # decoded string "50 (Min/Max 20/53)" is the only lifetime record.
        if aid == 194:
            m = re.search(r"Min/Max\s+(-?\d+)/(-?\d+)", raw.get("string") or "")
            if m:
                temp_min, temp_max = int(m.group(1)), int(m.group(2))
        entry = {"id": aid, "name": a.get("name"), "raw": raw_val,
                 "normalized": a.get("value"), "threshold": a.get("thresh")}
        if aid in FAILURE_ATTRS:
            attrs[FAILURE_ATTRS[aid]] = entry
            if raw_val:
                flagged.append(FAILURE_ATTRS[aid])
        elif aid in LINK_ATTRS:
            attrs[LINK_ATTRS[aid]] = entry
            if raw_val:
                link_flagged.append(LINK_ATTRS[aid])
    r["attributes"] = attrs
    r["flagged_attributes"] = flagged
    r["link_flagged_attributes"] = link_flagged

    temp = data.get("temperature") or {}
    r["temperature_c"] = temp.get("current")
    r["temperature_min_c"] = temp.get("lifetime_min", temp_min)
    r["temperature_max_c"] = temp.get("lifetime_max", temp_max)

    table = ((data.get("ata_smart_self_test_log") or {}).get("standard") or {}).get("table") or []
    r["last_self_test"] = None
    if table:
        t = table[0]
        r["last_self_test"] = {
            "type": (t.get("type") or {}).get("string"),
            "status": (t.get("status") or {}).get("string"),
            "passed": (t.get("status") or {}).get("passed"),
            "lifetime_hours": t.get("lifetime_hours"),
        }

    # "unknown" (bridge blocks SMART) is distinct from "failing".
    if not r["smart_available"]:
        r["health"] = "unknown"
    elif not r["passed"] or flagged:
        r["health"] = "failing"
    else:
        r["health"] = "ok"
    r["healthy"] = r["health"] == "ok"
    return r


# --- Capacity, USB links, system ---------------------------------------------------

def dev_id(path):
    """"major:minor" of the device behind a path, or None."""
    try:
        st = os.stat(path)
        return f"{os.major(st.st_dev)}:{os.minor(st.st_dev)}"
    except OSError:
        return None


def collect_capacity(mounts, md):
    """Usage of each configured mount. A mount is mirrored when it lives on the
    md array; that is read from the device numbers, not configured, so it
    cannot be wrong."""
    md_dev = read_file(f"{SYS}/block/{md}/dev") if md else None
    out = []
    for path, label in mounts:
        entry = {"mount": path, "label": label, "mirrored": False, "error": None}
        try:
            if path != "/" and not os.path.ismount(path):
                raise OSError("not mounted")
            st = os.statvfs(path)
            total = st.f_blocks * st.f_frsize
            used = total - st.f_bfree * st.f_frsize
            entry.update({
                "mirrored": md_dev is not None and dev_id(path) == md_dev,
                "total_bytes": total,
                "used_bytes": used,
                # f_bavail excludes root-reserved blocks: what a user can use.
                "available_bytes": st.f_bavail * st.f_frsize,
                "percent_used": round(used * 100.0 / total, 1) if total else 0.0,
            })
            entry["warn"] = entry["percent_used"] >= 85.0
            # Trash holds real space; a deleted file frees nothing until then.
            trash = os.path.join(path, ".trash")
            entry["trash_bytes"] = du_bytes(trash) if os.path.isdir(trash) else 0
        except OSError as e:
            entry["error"] = e.strerror or str(e)
        out.append(entry)
    return out


def du_bytes(path):
    total = 0
    for root, _dirs, files in os.walk(path, onerror=lambda _e: None):
        for f in files:
            try:
                total += os.lstat(os.path.join(root, f)).st_size
            except OSError:
                continue
    return total


def collect_usb(devices):
    """Per-disk USB link speed and driver, found by walking up the disk's sysfs
    chain to the USB interface that owns it."""
    links = {}
    for disk in devices:
        info = {"driver": None, "speed_mbps": None, "error": None}
        try:
            node = os.path.realpath(f"{SYS}/block/{disk}")
            for _ in range(12):
                node = os.path.dirname(node)
                if not node.startswith(SYS) or node == SYS:
                    break
                drv = os.path.join(node, "driver")
                if os.path.islink(drv):
                    name = os.path.basename(os.path.realpath(drv))
                    if name in ("uas", "usb-storage"):
                        info["driver"] = name
                        # Speed is on the USB device, one level above.
                        speed = read_file(os.path.join(os.path.dirname(node), "speed"))
                        if speed:
                            try:
                                info["speed_mbps"] = int(float(speed))
                            except ValueError:
                                pass
                        break
        except OSError as e:
            info["error"] = str(e)
        # Data drives want 5000 Mb/s on uas. Not on USB at all is fine too.
        info["optimal"] = info["driver"] is None or (info["driver"] == "uas" and (info["speed_mbps"] or 0) >= 5000)
        links[disk] = info
    return links


def decode_throttle(bits):
    flags = []
    for bit, label in (
        (0, "under_voltage_now"), (1, "arm_freq_capped_now"),
        (2, "currently_throttled"), (3, "soft_temp_limit_now"),
        (16, "under_voltage_occurred"), (17, "arm_freq_capped_occurred"),
        (18, "throttling_occurred"), (19, "soft_temp_limit_occurred"),
    ):
        if bits & (1 << bit):
            flags.append(label)
    return flags


def collect_system():
    s = {}
    ok, raw, err = run([VCGENCMD, "measure_temp"])
    m = re.search(r"temp=([\d.]+)", raw) if ok else None
    if m:
        s["soc_temp_c"] = float(m.group(1))
    else:
        # Not a Raspberry Pi (or no vcgencmd): use the first thermal zone.
        milli = read_file(f"{SYS}/class/thermal/thermal_zone0/temp")
        s["soc_temp_c"] = round(int(milli) / 1000, 1) if milli and milli.lstrip("-").isdigit() else None

    ok, raw, err = run([VCGENCMD, "get_throttled"])
    m = re.search(r"throttled=(0x[0-9a-fA-F]+)", raw) if ok else None
    if m:
        bits = int(m.group(1), 16)
        s.update(throttled_hex=m.group(1), throttled=bits != 0, throttle_flags=decode_throttle(bits))
    else:
        s.update(throttled_hex=None, throttled=None, throttle_flags=[])

    # USB resets and disconnects: an early sign of power or bridge trouble.
    s["usb_events_7d"] = count_lines(
        [JOURNALCTL, "--since", "7 days ago", "-k", "--no-pager", "-o", "cat"], USB_EVENTS, timeout=120)
    s["journal_persistent"] = os.path.isdir("/var/log/journal")

    up = read_file(f"{PROC}/uptime", "")
    s["uptime_seconds"] = int(float(up.split()[0])) if up else None
    load = read_file(f"{PROC}/loadavg", "")
    s["load_avg"] = [float(x) for x in load.split()[:3]] if load else None
    mem = {}
    for line in (read_file(f"{PROC}/meminfo", "") or "").splitlines():
        k, _, v = line.partition(":")
        if v.strip():
            mem[k] = int(v.split()[0]) * 1024
    s["memory_total_bytes"] = mem.get("MemTotal")
    s["memory_available_bytes"] = mem.get("MemAvailable")
    return s


# --- The document ---------------------------------------------------------------------

def gather(mounts, md):
    """One full collection. Never raises: on an unexpected error it returns a
    document carrying fatal_error, so the dashboard says the collector is
    broken instead of showing nothing."""
    started = time.time()
    try:
        devices, dev_err = block_devices()
        doc = {
            "schema_version": SCHEMA_VERSION,
            "generated_at": int(started),
            "generated_at_iso": time.strftime("%Y-%m-%dT%H:%M:%S%z", time.localtime(started)),
            "hostname": os.uname().nodename,
            "errors": [f"lsblk: {dev_err}"] if dev_err else [],
        }
        doc["raid"] = collect_raid(md, devices)
        if doc["raid"].get("error"):
            doc["errors"].append(f"raid: {doc['raid']['error']}")

        members = raid_member_disks(md, devices)
        boot = root_disk()
        doc["drives"] = []
        for disk in sorted(members | set(devices)):
            s = smart_for(disk, devices.get(disk, {}).get("serial", ""))
            s["in_raid"] = disk in members
            s["boot_device"] = disk == boot
            doc["drives"].append(s)
            if s.get("error"):
                doc["errors"].append(f"smart {disk}: {s['error']}")

        doc["capacity"] = collect_capacity(mounts, md)
        doc["usb"] = collect_usb(devices)
        doc["system"] = collect_system()
        doc["collection_seconds"] = round(time.time() - started, 2)
        return doc
    except Exception as e:  # noqa: BLE001
        return {"schema_version": SCHEMA_VERSION, "generated_at": int(started),
                "hostname": os.uname().nodename, "errors": [], "fatal_error": str(e)}


def post(url, token, body):
    req = urllib.request.Request(
        url, data=body, method="POST",
        headers={"Content-Type": "application/json", "Authorization": f"Bearer {token}"},
    )
    with urllib.request.urlopen(req, timeout=10) as r:
        return r.status


def main(argv, env=os.environ):
    mounts = parse_mounts(env.get("MOUNTS", "/=Boot"))
    md = find_md(env.get("MD_DEVICE", ""))
    if "--print" in argv:
        print(json.dumps(gather(mounts, md), indent=2))
        return 0

    url = env.get("STORAGE_MONITOR_URL", "")
    if not url.startswith(("http://", "https://")):
        print("STORAGE_MONITOR_URL must be an http(s) URL", file=sys.stderr)
        return 2
    try:
        with open(env.get("STORAGE_MONITOR_TOKEN_FILE", "/etc/storage-monitor/token")) as f:
            token = f.read().strip()
    except OSError as exc:
        print(f"cannot read the token file: {exc}", file=sys.stderr)
        return 2
    gather_every = max(60.0, float(env.get("GATHER_EVERY", "300")))
    send_every = max(5.0, float(env.get("SEND_EVERY", "30")))

    stop = threading.Event()
    signal.signal(signal.SIGTERM, lambda *_: stop.set())
    print(f"gathering every {gather_every:.0f}s on {md or 'no md array'}, "
          f"posting to {url} every {send_every:.0f}s", flush=True)
    body, gathered, failing = None, None, False
    while not stop.is_set():
        if gathered is None or time.monotonic() - gathered >= gather_every:
            gathered = time.monotonic()
            doc = gather(mounts, md)
            body = json.dumps(doc, separators=(",", ":")).encode()
        try:
            post(url, token, body)
            if failing:
                print("posting again", flush=True)
            failing = False
        except Exception as exc:  # noqa: BLE001 - log once per outage, keep going
            if not failing:
                print(f"post failed: {exc}", flush=True)
            failing = True
        stop.wait(send_every)
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
