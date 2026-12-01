package web

import (
	"testing"
	"time"

	"storage-monitor/internal/status"
)

func ptrInt(v int) *int    { return &v }
func ptrBool(v bool) *bool { return &v }

// A resyncing array is online but NOT redundant. The dashboard must not present
// it as protected -- this is the single most consequential display rule in the
// app, since it governs whether the user believes their data survives a failure.
func TestResyncingArrayIsNotProtected(t *testing.T) {
	v := buildRAID(status.RAID{
		Present:    true,
		State:      "clean, resyncing",
		Status:     "syncing",
		Protected:  false,
		Healthy:    true,
		SyncAction: "resync",
		Resync: &status.Resync{
			Percent: 30.0, SpeedBps: 160_000_000, ETASeconds: ptrInt(7200),
		},
	})

	if v.Protected {
		t.Error("resyncing array must not be reported as protected")
	}
	if !v.Syncing {
		t.Error("expected Syncing to be true")
	}
	if v.Severity != SevInfo {
		t.Errorf("resync should be informational, got %v", v.Severity)
	}
	if v.SyncETA != "2h" {
		t.Errorf("ETA = %q, want %q", v.SyncETA, "2h")
	}
}

func TestDegradedArrayIsCritical(t *testing.T) {
	v := buildRAID(status.RAID{
		Present: true, State: "clean, degraded", Status: "degraded",
		FailedDevices: ptrInt(1),
	})
	if v.Severity != SevCritical {
		t.Errorf("degraded array severity = %v, want critical", v.Severity)
	}
	if v.Protected {
		t.Error("degraded array must not be protected")
	}
}

func TestCleanArrayIsProtected(t *testing.T) {
	v := buildRAID(status.RAID{
		Present: true, State: "clean", Status: "clean", Protected: true, Healthy: true,
		Members: []status.RAIDMember{
			{Device: "/dev/sda1", Healthy: true, State: "active sync"},
			{Device: "/dev/sdb1", Healthy: true, State: "active sync"},
		},
	})
	if v.Severity != SevOK || !v.Protected {
		t.Errorf("clean array: severity=%v protected=%v, want ok/true", v.Severity, v.Protected)
	}
}

// Nonzero mismatch_cnt means the mirror halves disagreed during a scrub. Worth
// a warning, but it is not a drive failure.
func TestMismatchCountWarns(t *testing.T) {
	v := buildRAID(status.RAID{
		Present: true, State: "clean", Status: "clean", Protected: true,
		MismatchCnt: 8,
		Members:     []status.RAIDMember{{Healthy: true}},
	})
	if !v.MismatchWarn || v.Severity != SevWarn {
		t.Errorf("mismatch: warn=%v severity=%v, want true/warn", v.MismatchWarn, v.Severity)
	}
}

// Attributes 5/197/198 predict failure. Any nonzero value must escalate the
// drive to critical.
func TestFailurePredictorsAreCritical(t *testing.T) {
	doc := &status.Document{
		Drives: []status.Drive{{
			Device: "/dev/sda", Health: "ok", Passed: ptrBool(true), SMARTAvailable: true,
			InRAID: true,
			Attributes: map[string]status.Attribute{
				"pending_sectors": {ID: 197, Name: "Current_Pending_Sector", Raw: 3},
			},
		}},
		USB: map[string]status.Link{"sda": {Driver: "uas", SpeedMbps: ptrInt(5000), Optimal: true}},
	}
	got := buildDrives(doc)[0]
	if got.Severity != SevCritical {
		t.Errorf("nonzero pending sectors: severity=%v, want critical", got.Severity)
	}
	if len(got.Predictors) != 1 || !got.Predictors[0].Bad {
		t.Errorf("expected the pending-sector attribute to be flagged bad: %+v", got.Predictors)
	}
}

// Attribute 199 (CRC) implicates the cable or USB bridge, not the disk. It must
// warn without escalating to a drive-failure alarm.
func TestCRCErrorsWarnButAreNotCritical(t *testing.T) {
	doc := &status.Document{
		Drives: []status.Drive{{
			Device: "/dev/sda", Health: "ok", Passed: ptrBool(true), SMARTAvailable: true,
			Attributes: map[string]status.Attribute{
				"crc_errors": {ID: 199, Name: "UDMA_CRC_Error_Count", Raw: 12},
			},
		}},
		USB: map[string]status.Link{"sda": {Driver: "uas", SpeedMbps: ptrInt(5000), Optimal: true}},
	}
	got := buildDrives(doc)[0]
	if got.Severity != SevWarn {
		t.Errorf("CRC errors: severity=%v, want warn (not critical)", got.Severity)
	}
	if got.CRC == nil || !got.CRC.Bad {
		t.Error("expected CRC attribute to be present and flagged")
	}
}

// The boot SSD's USB bridge does not forward SMART. That is an enclosure
// limitation, not a failing drive, and must not raise a false alarm.
func TestUnavailableSMARTIsInfoNotCritical(t *testing.T) {
	doc := &status.Document{
		Drives: []status.Drive{{
			Device: "/dev/sdc", Health: "unknown", SMARTAvailable: false, BootDevice: true,
		}},
		USB: map[string]status.Link{"sdc": {Driver: "usb-storage", SpeedMbps: ptrInt(480)}},
	}
	got := buildDrives(doc)[0]
	if got.Severity != SevInfo {
		t.Errorf("unavailable SMART: severity=%v, want info", got.Severity)
	}
}

// The boot device is knowingly on USB 2.0. Flagging it every load would train
// the user to ignore the dashboard.
func TestBootDeviceSlowLinkIsNotFlagged(t *testing.T) {
	doc := &status.Document{
		Drives: []status.Drive{{
			Device: "/dev/sdc", Health: "ok", Passed: ptrBool(true), SMARTAvailable: true,
			BootDevice: true,
		}},
		USB: map[string]status.Link{"sdc": {Driver: "usb-storage", SpeedMbps: ptrInt(480), Optimal: false}},
	}
	if got := buildDrives(doc)[0]; got.Severity != SevOK {
		t.Errorf("boot device on USB 2.0: severity=%v, want ok", got.Severity)
	}
}

// A data drive dropping off UAS or to USB 2.0 speeds is a real problem.
func TestDataDriveSlowLinkWarns(t *testing.T) {
	doc := &status.Document{
		Drives: []status.Drive{{
			Device: "/dev/sda", Health: "ok", Passed: ptrBool(true), SMARTAvailable: true,
			InRAID: true,
		}},
		USB: map[string]status.Link{"sda": {Driver: "usb-storage", SpeedMbps: ptrInt(480), Optimal: false}},
	}
	if got := buildDrives(doc)[0]; got.Severity != SevWarn {
		t.Errorf("data drive on degraded link: severity=%v, want warn", got.Severity)
	}
}

func TestMountProtectionLabels(t *testing.T) {
	got := buildMounts([]status.Mount{
		{Mount: "/mnt/vault", Mirrored: true, TotalBytes: 100, UsedBytes: 10, PercentUsed: 10},
		{Mount: "/mnt/media1", Mirrored: false, TotalBytes: 100, UsedBytes: 10, PercentUsed: 10},
		{Mount: "/", Mirrored: false, TotalBytes: 100, UsedBytes: 10, PercentUsed: 10},
	})

	if got[0].Protection != "Mirrored" {
		t.Errorf("vault protection = %q, want Mirrored", got[0].Protection)
	}
	// The wording must be unambiguous: this is the guardrail against putting
	// irreplaceable data on an unmirrored disk.
	if got[1].Protection != "No redundancy" {
		t.Errorf("media1 protection = %q, want 'No redundancy'", got[1].Protection)
	}
	if got[2].Protection != "System" {
		t.Errorf("root protection = %q, want System", got[2].Protection)
	}
}

func TestCapacityThresholds(t *testing.T) {
	for _, tc := range []struct {
		pct  float64
		want Severity
	}{
		{50, SevOK}, {84.9, SevOK}, {85, SevWarn}, {94.9, SevWarn}, {95, SevCritical}, {99, SevCritical},
	} {
		got := buildMounts([]status.Mount{{Mount: "/mnt/media1", PercentUsed: tc.pct, TotalBytes: 100}})[0]
		if got.Severity != tc.want {
			t.Errorf("%.1f%% used: severity=%v, want %v", tc.pct, got.Severity, tc.want)
		}
	}
}

// Stale data must never render as a confident "all healthy". Showing a 40
// minute old all-clear while a drive is dying is the worst outcome for this app.
func TestStaleSnapshotDowngradesOverall(t *testing.T) {
	snap := &status.Snapshot{
		Stale: true,
		Age:   40 * time.Minute,
		Doc: &status.Document{
			SchemaVersion: status.SchemaVersion,
			GeneratedAt:   time.Now().Add(-40 * time.Minute).Unix(),
			RAID:          status.RAID{Present: true, State: "clean", Status: "clean", Protected: true, Members: []status.RAIDMember{{Healthy: true}}},
		},
	}
	page := BuildPage(snap)
	if page.Overall < SevWarn {
		t.Errorf("stale page overall = %v, want at least warn", page.Overall)
	}
	if page.OverallText != "Status data is stale" {
		t.Errorf("OverallText = %q, want stale message", page.OverallText)
	}
}

func TestLoadErrorRendersCritical(t *testing.T) {
	page := BuildPage(&status.Snapshot{LoadError: "cannot read file"})
	if page.Overall != SevCritical || page.LoadError == "" {
		t.Errorf("load error: overall=%v loadErr=%q", page.Overall, page.LoadError)
	}
}

// Overall severity must reflect the worst thing on the page, not just the RAID.
func TestOverallTakesWorstSeverity(t *testing.T) {
	snap := &status.Snapshot{
		Doc: &status.Document{
			SchemaVersion: status.SchemaVersion,
			GeneratedAt:   time.Now().Unix(),
			RAID:          status.RAID{Present: true, State: "clean", Status: "clean", Protected: true, Members: []status.RAIDMember{{Healthy: true}}},
			Capacity:      []status.Mount{{Mount: "/mnt/media1", PercentUsed: 97, TotalBytes: 100}},
		},
	}
	if page := BuildPage(snap); page.Overall != SevCritical {
		t.Errorf("overall = %v, want critical (full disk despite healthy array)", page.Overall)
	}
}

func TestFormatBytes(t *testing.T) {
	for _, tc := range []struct {
		in   int64
		want string
	}{
		{0, "0 B"}, {999, "999 B"}, {1024, "1.0 KiB"},
		{1649132175360, "1.5 TiB"}, {12 * 1024 * 1024 * 1024, "12.0 GiB"},
	} {
		if got := formatBytes(tc.in); got != tc.want {
			t.Errorf("formatBytes(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestHumanDuration(t *testing.T) {
	for _, tc := range []struct {
		in   time.Duration
		want string
	}{
		{30 * time.Second, "30s"}, {5 * time.Minute, "5m"},
		{2 * time.Hour, "2h"}, {90 * time.Minute, "1h 30m"},
		{25 * time.Hour, "1d 1h"},
	} {
		if got := humanDuration(tc.in); got != tc.want {
			t.Errorf("humanDuration(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
