// Package demo makes up a plausible storage host for demo mode: no collector,
// no host access. Every name and serial here is invented.
package demo

import (
	"time"

	"storage-monitor/internal/status"
)

// Scenario names, in the order the demo banner lists them.
var Scenarios = []string{"healthy", "rebuilding", "degraded", "stale", "waiting"}

// Valid reports whether name is a known scenario.
func Valid(name string) bool {
	for _, s := range Scenarios {
		if s == name {
			return true
		}
	}
	return false
}

// Snapshot returns the scenario as of now. Unknown names give "healthy".
func Snapshot(scenario string, now time.Time) *status.Snapshot {
	if scenario == "waiting" {
		return &status.Snapshot{LoadError: status.NoReport, Stale: true}
	}
	d := healthy(now)
	switch scenario {
	case "rebuilding":
		d.RAID.State = "clean, degraded, recovering"
		d.RAID.Status, d.RAID.Protected, d.RAID.SyncAction = "syncing", false, "recover"
		d.RAID.Resync = &status.Resync{
			Percent: 41.7, DoneBytes: 688 << 30, TotalBytes: 1650 << 30,
			SpeedBps: 160 << 20, ETASeconds: ptr(6200),
		}
		d.RAID.Members[1].State, d.RAID.Members[1].Healthy = "spare rebuilding", false
	case "degraded":
		d.RAID.State = "clean, degraded"
		d.RAID.Status, d.RAID.Protected, d.RAID.Healthy = "degraded", false, false
		d.RAID.Degraded, d.RAID.ActiveDevices, d.RAID.FailedDevices = 1, ptr(1), ptr(1)
		d.RAID.Members[1].State, d.RAID.Members[1].Healthy = "faulty", false
		bad := &d.Drives[1]
		bad.Health, bad.Healthy, bad.Passed = "failing", false, ptr(false)
		bad.Attributes["reallocated_sectors"] = attr(5, "Reallocated_Sector_Ct", 312)
		bad.Attributes["pending_sectors"] = attr(197, "Current_Pending_Sector", 24)
		bad.Flagged = []string{"reallocated_sectors", "pending_sectors"}
	case "stale":
		d.GeneratedAt = now.Add(-47 * time.Minute).Unix()
	}
	return status.Fresh(d, now)
}

func healthy(now time.Time) *status.Document {
	gen := now.Add(-90 * time.Second)
	return &status.Document{
		SchemaVersion: status.SchemaVersion,
		GeneratedAt:   gen.Unix(),
		GeneratedISO:  gen.Format(time.RFC3339),
		Hostname:      "storage-demo",
		RAID: status.RAID{
			Present: true, Device: "/dev/md0", Level: "raid1", State: "clean",
			Status: "clean", Protected: true, Healthy: true, SyncAction: "idle",
			UUID:        "00000000:00000000:00000000:00000000",
			RaidDevices: ptr(2), ActiveDevices: ptr(2), WorkingDevices: ptr(2),
			FailedDevices: ptr(0), SpareDevices: ptr(0),
			Members: []status.RAIDMember{
				{Number: 0, RaidDevice: 0, State: "active sync", Device: "/dev/sda1", Disk: "sda", Serial: "DEMO0001", Healthy: true},
				{Number: 1, RaidDevice: 1, State: "active sync", Device: "/dev/sdb1", Disk: "sdb", Serial: "DEMO0002", Healthy: true},
			},
		},
		Drives: []status.Drive{
			hdd("sda", "DEMO0001", 25_503, 38, 20, 53),
			hdd("sdb", "DEMO0002", 29_581, 40, 18, 55),
			{
				Device: "/dev/sdc", DeviceType: "sat", Model: "Example NVMe 500GB", Serial: "DEMO0003",
				Capacity: ptr64(500 << 30), Health: "unknown", Note: "bridge does not report SMART status",
				BootDevice: true, Attributes: map[string]status.Attribute{},
			},
		},
		Capacity: []status.Mount{
			mount("/mnt/vault", "Vault", true, 1650, 412, 0),
			mount("/mnt/media1", "Media 1", false, 2310, 1520, 12<<30),
			mount("/mnt/media2", "Media 2", false, 2310, 305, 0),
			mount("/", "Boot", false, 457, 121, 0),
		},
		USB: map[string]status.Link{
			"sda": {Driver: "uas", SpeedMbps: ptr(5000), Optimal: true},
			"sdb": {Driver: "uas", SpeedMbps: ptr(5000), Optimal: true},
			"sdc": {Driver: "usb-storage", SpeedMbps: ptr(480)},
		},
		System: status.System{
			SoCTempC: ptrF(52.3), ThrottledHex: "0x0", Throttled: ptr(false),
			USBEvents7d: ptr(0), JournalPersistent: true,
			UptimeSeconds: ptr64(41 * 86400), LoadAvg: []float64{0.42, 0.51, 0.48},
			MemTotalBytes: ptr64(8 << 30), MemAvailBytes: ptr64(5 << 30),
		},
		CollectSec: 3.2,
	}
}

func hdd(disk, serial string, hours, temp, tmin, tmax int) status.Drive {
	return status.Drive{
		Device: "/dev/" + disk, DeviceType: "sat", Model: "Example DC HDD 4TB", Serial: serial,
		Firmware: "D1", Capacity: ptr64(4_000_787_030_016), RPM: ptr(7200),
		PowerOnHours: ptr(hours), PowerCycles: ptr(61),
		Health: "ok", Healthy: true, Passed: ptr(true), SMARTAvailable: true,
		TempC: ptr(temp), TempMinC: ptr(tmin), TempMaxC: ptr(tmax),
		Attributes: map[string]status.Attribute{
			"reallocated_sectors":   attr(5, "Reallocated_Sector_Ct", 0),
			"pending_sectors":       attr(197, "Current_Pending_Sector", 0),
			"offline_uncorrectable": attr(198, "Offline_Uncorrectable", 0),
			"crc_errors":            attr(199, "UDMA_CRC_Error_Count", 0),
		},
		LastSelfTest: &status.SelfTest{Type: "Extended offline", Status: "Completed without error", Passed: ptr(true), LifetimeHours: ptr(hours - 150)},
		InRAID:       true,
	}
}

func mount(path, label string, mirrored bool, totalGiB, usedGiB, trash int64) status.Mount {
	total, used := totalGiB<<30, usedGiB<<30
	pct := float64(int(float64(used)*1000/float64(total))) / 10
	return status.Mount{
		Mount: path, Label: label, Mirrored: mirrored,
		TotalBytes: total, UsedBytes: used, AvailableBytes: total - used,
		PercentUsed: pct, Warn: pct >= 85, TrashBytes: trash,
	}
}

func attr(id int, name string, raw int64) status.Attribute {
	return status.Attribute{ID: id, Name: name, Raw: raw, Normalized: 100, Threshold: 10}
}

func ptr[T any](v T) *T       { return &v }
func ptr64(v int64) *int64    { return &v }
func ptrF(v float64) *float64 { return &v }
