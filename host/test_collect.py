"""Tests for the host collector, against a fake /sys and fake smartctl, mdadm
and lsblk. Linux only; run with:  python3 -m unittest host/test_collect.py
"""

import http.server
import importlib.util
import json
import os
import sys
import tempfile
import threading
import tracemalloc
import unittest
from pathlib import Path

HERE = Path(__file__).resolve().parent


def load():
    spec = importlib.util.spec_from_file_location("collect", HERE / "storage-monitor-collect.py")
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


MDADM_CLEAN = """/dev/md0:
           Version : 1.2
        Raid Level : raid1
      Raid Devices : 2
     Total Devices : 2
             State : clean
    Active Devices : 2
   Working Devices : 2
    Failed Devices : 0
     Spare Devices : 0
              UUID : 01234567:89abcdef:01234567:89abcdef

    Number   Major   Minor   RaidDevice State
       0       8        1        0      active sync   /dev/sda1
       1       8       17        1      active sync   /dev/sdb1
"""

MDADM_DEGRADED = MDADM_CLEAN.replace("State : clean", "State : clean, degraded").replace(
    "Failed Devices : 0", "Failed Devices : 1").replace(
    "       1       8       17        1      active sync   /dev/sdb1",
    "       -       0        0        1      removed\n       1       8       17        -      faulty   /dev/sdb1")

SMART_OK = {
    "model_name": "Test HDD", "serial_number": "SER-A",
    "smart_status": {"passed": True},
    "temperature": {"current": 41},
    "power_on_time": {"hours": 1234},
    "ata_smart_attributes": {"table": [
        {"id": 5, "name": "Reallocated_Sector_Ct", "raw": {"value": 0}},
        {"id": 194, "name": "Temperature_Celsius", "raw": {"value": 123456789, "string": "41 (Min/Max 18/55)"}},
        {"id": 197, "name": "Current_Pending_Sector", "raw": {"value": 0}},
        {"id": 199, "name": "UDMA_CRC_Error_Count", "raw": {"value": 3}},
    ]},
    "ata_smart_self_test_log": {"standard": {"table": [
        {"type": {"string": "Short offline"}, "status": {"string": "Completed without error", "passed": True},
         "lifetime_hours": 1200}]}},
}


class Fake:
    """A temp dir with a fake /sys and fake binaries, patched into the module."""

    def __init__(self, mod, mdadm=MDADM_CLEAN, smart=SMART_OK):
        self.tmp = tempfile.TemporaryDirectory()
        root = Path(self.tmp.name)
        sys_ = root / "sys"
        md = sys_ / "block" / "md0"
        (md / "md").mkdir(parents=True)
        (md / "slaves").mkdir()
        (md / "slaves" / "sda1").touch()
        (md / "slaves" / "sdb1").touch()
        for k, v in {"sync_action": "idle", "mismatch_cnt": "0", "degraded": "0", "sync_completed": "none"}.items():
            (md / "md" / k).write_text(v + "\n")
        # md0's device number is the one "/" has, so "/" counts as mirrored.
        st = os.stat("/")
        (md / "dev").write_text(f"{os.major(st.st_dev)}:{os.minor(st.st_dev)}\n")
        self.md = md
        bin_ = root / "bin"
        bin_.mkdir()
        (root / "mdadm.out").write_text(mdadm)
        (root / "smart.json").write_text(json.dumps(smart))
        lsblk = {"blockdevices": [
            {"name": "sda", "serial": "SER-A", "size": "3.6T", "type": "disk"},
            {"name": "sdb", "serial": "SER-B", "size": "3.6T", "type": "disk"},
            {"name": "zram0", "serial": None, "size": "2G", "type": "disk"},
        ]}
        (root / "lsblk.json").write_text(json.dumps(lsblk))
        self.script(bin_ / "mdadm", f'cat {root}/mdadm.out')
        self.script(bin_ / "smartctl", f'[ "$3" = sat ] && cat {root}/smart.json; exit 4')
        # lsblk -J ... | lsblk -no PKNAME /dev/sdXN -> sdX
        self.script(bin_ / "lsblk", f'if [ "$1" = -J ]; then cat {root}/lsblk.json; '
                                    'else basename "$3" | sed "s/[0-9]*$//"; fi')
        mod.SYS = str(sys_)
        mod.MDADM, mod.SMARTCTL, mod.LSBLK = str(bin_ / "mdadm"), str(bin_ / "smartctl"), str(bin_ / "lsblk")
        mod.VCGENCMD = mod.JOURNALCTL = str(bin_ / "missing")

    @staticmethod
    def script(path, body):
        path.write_text("#!/bin/sh\n" + body + "\n")
        path.chmod(0o755)

    def close(self):
        self.tmp.cleanup()


class Collect(unittest.TestCase):
    def setUp(self):
        self.m = load()
        self.fake = Fake(self.m)

    def tearDown(self):
        self.fake.close()

    def test_parse_mounts(self):
        self.assertEqual(self.m.parse_mounts("/=Boot, /mnt/vault=Vault ,/mnt/x,, nope=Bad"),
                         [("/", "Boot"), ("/mnt/vault", "Vault"), ("/mnt/x", "")])

    def test_find_md(self):
        self.assertEqual(self.m.find_md(""), "md0")
        self.assertEqual(self.m.find_md("/dev/md5"), "md5")

    def test_gather_clean(self):
        doc = self.m.gather([("/", "Boot"), ("/definitely/not/here", "Gone")], "md0")
        self.assertEqual(doc["schema_version"], 2)
        r = doc["raid"]
        self.assertEqual((r["status"], r["protected"], r["level"], r["device"]), ("clean", True, "raid1", "/dev/md0"))
        self.assertEqual([m["serial"] for m in r["members"]], ["SER-A", "SER-B"])
        self.assertEqual([d["device"] for d in doc["drives"]], ["/dev/sda", "/dev/sdb"])  # zram skipped
        d = doc["drives"][0]
        self.assertEqual((d["health"], d["in_raid"], d["device_type"]), ("ok", True, "sat"))
        self.assertEqual((d["temperature_min_c"], d["temperature_max_c"]), (18, 55))
        self.assertEqual((d["flagged_attributes"], d["link_flagged_attributes"]), ([], ["crc_errors"]))
        boot, gone = doc["capacity"]
        self.assertEqual((boot["label"], boot["mirrored"], boot["error"]), ("Boot", True, None))
        self.assertGreater(boot["total_bytes"], 0)
        self.assertEqual(gone["error"], "not mounted")
        self.assertIsNone(doc.get("fatal_error"))
        json.dumps(doc)  # must serialize

    def test_partitions_need_no_more_lsblk_runs(self):
        want = self.m.gather([], "md0")  # the fake lsblk lists no partitions
        path = Path(self.fake.tmp.name) / "lsblk.json"
        lsblk = json.loads(path.read_text())
        for d in lsblk["blockdevices"][:2]:
            d["children"] = [{"name": d["name"] + "1", "type": "part",
                              "children": [{"name": "md0", "type": "raid1"}]}]
        path.write_text(json.dumps(lsblk))
        calls, run = [], self.m.run
        self.m.run = lambda cmd, timeout=60: calls.append(cmd) or run(cmd, timeout)
        got = self.m.gather([], "md0")
        self.assertEqual(got["raid"]["members"], want["raid"]["members"])
        self.assertEqual([d["in_raid"] for d in got["drives"]], [True, True])
        # The list, and the disk behind "/".
        self.assertEqual(len([c for c in calls if c[0] == self.m.LSBLK]), 2)

    def test_degraded_and_resync(self):
        self.fake.close()
        self.fake = Fake(self.m, mdadm=MDADM_DEGRADED)
        r = self.m.gather([], "md0")["raid"]
        self.assertEqual((r["status"], r["protected"], r["failed_devices"]), ("degraded", False, 1))
        self.assertFalse(r["members"][1]["healthy"])

        self.fake.close()
        self.fake = Fake(self.m)
        (self.fake.md / "md" / "sync_action").write_text("resync\n")
        (self.fake.md / "md" / "sync_completed").write_text("500 / 1000\n")
        (self.fake.md / "md" / "sync_speed").write_text("1000\n")
        r = self.m.gather([], "md0")["raid"]
        self.assertEqual((r["status"], r["protected"], r["healthy"]), ("syncing", False, True))
        self.assertEqual(r["resync"]["percent"], 50.0)

    def test_smart_type_is_remembered(self):
        tried = []
        works = {"sda": "auto"}  # disk -> the type that answers

        def run(cmd, timeout=60):
            dtype, disk = cmd[3], cmd[5].removeprefix("/dev/")
            tried.append(dtype)
            return True, json.dumps(SMART_OK if works.get(disk) == dtype else {"smartctl": {}}), None

        self.m.run = run
        self.assertEqual(self.m.smart_for("sda", "A")["device_type"], "auto")
        self.assertEqual(tried, ["sat", "sntjmicron", "usbjmicron", "auto"])
        tried.clear()
        self.assertEqual(self.m.smart_for("sda", "A")["health"], "ok")
        self.assertEqual(tried, ["auto"])
        # Another enclosure: the old type no longer answers, the rest is tried.
        works["sda"] = "sat"
        tried.clear()
        self.assertEqual(self.m.smart_for("sda", "A")["device_type"], "sat")
        self.assertEqual(tried, ["auto", "sat"])

    def test_failing_drive(self):
        bad = json.loads(json.dumps(SMART_OK))
        bad["ata_smart_attributes"]["table"][0]["raw"]["value"] = 8
        self.assertEqual(self.m.parse_smart(bad)["health"], "failing")
        nostat = {k: v for k, v in SMART_OK.items() if k != "smart_status"}
        p = self.m.parse_smart(nostat)
        self.assertEqual((p["health"], p["smart_available"]), ("unknown", False))

    def test_no_tools_no_array(self):
        self.m.LSBLK = self.m.MDADM = self.m.SMARTCTL = "/nonexistent"
        doc = self.m.gather([("/", "")], "")
        self.assertFalse(doc["raid"]["present"])
        self.assertIn("raid: no md array found", doc["errors"])
        self.assertTrue(any(e.startswith("lsblk:") for e in doc["errors"]))
        self.assertFalse(doc["capacity"][0]["mirrored"])
        self.assertIsNone(doc.get("fatal_error"))

    def test_unexpected_error_becomes_fatal_error(self):
        self.m.collect_capacity = lambda *a: 1 / 0
        doc = self.m.gather([], "md0")
        self.assertIn("division by zero", doc["fatal_error"])
        self.assertGreater(doc["generated_at"], 0)


class CountLines(unittest.TestCase):
    def count(self, code, timeout=30):
        m = load()
        return m.count_lines([sys.executable, "-c", code], m.USB_EVENTS, timeout)

    def test_counts_each_line_once_in_any_case(self):
        log = ("usb 2-1: reset SuperSpeed USB device\\nveth0: entered promiscuous mode\\n"
               "sd 0:0:0:0: UAS_EH_abort_handler reset superspeed\\nbad \\xff byte\\n"
               "usb 2-2: usb Disconnect, device number 3")
        self.assertEqual(self.count(f"import sys; sys.stdout.buffer.write(b'{log}')"), 3)

    def test_no_match_is_zero_and_failure_is_none(self):
        self.assertEqual(self.count("print('quiet')"), 0)
        self.assertEqual(self.count("pass"), 0)
        self.assertEqual(self.count("print('USB disconnect', flush=True); raise SystemExit(1)"), 1)
        self.assertIsNone(self.count("raise SystemExit(1)"))
        self.assertIsNone(load().count_lines(["/nonexistent"], (b"x",), 5))

    def test_timeout_is_none(self):
        self.assertIsNone(self.count("import time; print('USB disconnect', flush=True); time.sleep(60)", timeout=1))

    def test_a_long_log_is_not_kept_in_memory(self):
        code = "for i in range(200000): print('veth%08x: entered promiscuous mode and some more text' % i)"
        tracemalloc.start()
        try:
            self.assertEqual(self.count(code + "\nprint('USB disconnect')"), 1)
            peak = tracemalloc.get_traced_memory()[1]
        finally:
            tracemalloc.stop()
        self.assertLess(peak, 2 << 20)  # the output is about 11 MB


class Post(unittest.TestCase):
    def test_post_sends_token_and_json(self):
        got = {}

        class H(http.server.BaseHTTPRequestHandler):
            def do_POST(self):
                got["auth"] = self.headers["Authorization"]
                got["type"] = self.headers["Content-Type"]
                got["body"] = self.rfile.read(int(self.headers["Content-Length"]))
                self.send_response(204)
                self.end_headers()

            def log_message(self, *a):
                pass

        srv = http.server.HTTPServer(("127.0.0.1", 0), H)
        threading.Thread(target=srv.handle_request, daemon=True).start()
        m = load()
        status = m.post(f"http://127.0.0.1:{srv.server_port}/api/ingest", "tok", b'{"a":1}')
        srv.server_close()
        self.assertEqual(status, 204)
        self.assertEqual(got, {"auth": "Bearer tok", "type": "application/json", "body": b'{"a":1}'})

    def test_main_needs_url_and_token(self):
        m = load()
        self.assertEqual(m.main([], env={}), 2)
        self.assertEqual(m.main([], env={"STORAGE_MONITOR_URL": "http://x/",
                                         "STORAGE_MONITOR_TOKEN_FILE": "/nonexistent"}), 2)


if __name__ == "__main__":
    unittest.main()
