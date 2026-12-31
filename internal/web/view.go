package web

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"storage-monitor/internal/release"
	"storage-monitor/internal/status"
)

// Severity ranks how alarming something is. Ordered so max() works.
type Severity int

const (
	SevOK Severity = iota
	SevInfo
	SevWarn
	SevCritical
)

func (s Severity) String() string {
	switch s {
	case SevCritical:
		return "critical"
	case SevWarn:
		return "warn"
	case SevInfo:
		return "info"
	default:
		return "ok"
	}
}

func maxSev(a, b Severity) Severity {
	if b > a {
		return b
	}
	return a
}

// Page is the full view model handed to the template. All formatting and
// severity decisions happen here rather than in the template, so they are
// testable and the template stays declarative.
type Page struct {
	// Prefix is the base path the app is served under ("" or "/storage"); the
	// template prepends it to asset URLs.
	Prefix string
	// Assets is the version of the static files, part of their URLs.
	Assets string
	// Demo mode: a banner with links to each made-up scenario.
	Demo      bool
	Scenario  string
	Scenarios []string

	// Release is the version that runs, and a newer one if there is.
	Release release.Notice

	Hostname   string
	Generated  string
	AgeText    string
	Stale      bool
	LoadError  string
	SchemaWarn bool
	Errors     []string

	// Overall is the worst severity anywhere on the page, used for the banner
	// and the browser tab title.
	Overall     Severity
	OverallText string

	RAID   RAIDView
	Drives []DriveView
	Mounts []MountView
	System SystemView
}

type RAIDView struct {
	Present  bool
	Device   string // /dev/md0
	Title    string // "RAID 1 array"
	Severity Severity
	// Headline is the one-line answer to "is my data safe right now".
	Headline string
	Detail   string
	State    string

	Protected bool
	Syncing   bool

	SyncAction  string
	SyncPercent float64
	SyncETA     string
	SyncSpeed   string
	SyncLabel   string

	MismatchCnt  int
	MismatchWarn bool

	Members []MemberView
	Error   string
}

type MemberView struct {
	Device   string
	Serial   string
	State    string
	Healthy  bool
	Severity Severity
}

type DriveView struct {
	Device   string
	Model    string
	Serial   string
	Role     string // "RAID1 member" / "boot" / "data"
	Severity Severity

	HealthText string
	PowerOn    string
	Capacity   string

	TempC    string
	TempMinC string
	TempMaxC string
	TempWarn bool

	// Predictors are attributes 5/197/198 -- nonzero means a genuinely
	// deteriorating disk.
	Predictors []AttrView
	// CRC is attribute 199, shown separately because it implicates the cable or
	// USB bridge rather than the drive.
	CRC      *AttrView
	SelfTest string
	LinkText string
	LinkOK   bool
	Note     string
	Error    string
}

type AttrView struct {
	ID    int
	Name  string
	Label string
	Raw   int64
	Bad   bool
}

type MountView struct {
	Mount      string
	Label      string
	Mirrored   bool
	Protection string
	Severity   Severity

	Used        string
	Total       string
	Available   string
	Percent     float64
	PercentText string
	BarClass    string
	Trash       string
	HasTrash    bool
	Error       string
}

type SystemView struct {
	SoCTemp       string
	SoCSeverity   Severity
	Throttled     string
	ThrottleSev   Severity
	ThrottleFlags []string
	USBEvents     string
	USBSeverity   Severity
	Uptime        string
	LoadAvg       string
	Memory        string
	JournalNote   string
}

// BuildPage converts a collector snapshot into the view model.
func BuildPage(s *status.Snapshot) *Page {
	p := &Page{}

	if s.LoadError != "" {
		p.LoadError = s.LoadError
		p.Overall = SevCritical
		p.OverallText = "Status unavailable"
		p.Stale = true
		return p
	}

	d := s.Doc
	p.Hostname = d.Hostname
	p.Errors = d.Errors
	p.Stale = s.Stale
	p.SchemaWarn = s.SchemaMismatch
	p.AgeText = humanDuration(s.Age) + " ago"

	if t := time.Unix(d.GeneratedAt, 0); d.GeneratedAt > 0 {
		p.Generated = t.Format("Mon 15:04:05 MST")
	}

	p.RAID = buildRAID(d.RAID)
	p.Drives = buildDrives(d)
	p.Mounts = buildMounts(d.Capacity)
	p.System = buildSystem(d.System)

	// Overall severity is the worst of everything shown.
	overall := p.RAID.Severity
	for _, dv := range p.Drives {
		overall = maxSev(overall, dv.Severity)
	}
	for _, m := range p.Mounts {
		overall = maxSev(overall, m.Severity)
	}
	overall = maxSev(overall, p.System.SoCSeverity)
	overall = maxSev(overall, p.System.ThrottleSev)
	overall = maxSev(overall, p.System.USBSeverity)

	// A stale document means we cannot vouch for any of the above. Downgrade to
	// at least a warning so the page never shows a confident "all good" from
	// data that stopped updating an hour ago.
	if s.Stale {
		overall = maxSev(overall, SevWarn)
	}
	if d.FatalError != "" {
		overall = SevCritical
		p.Errors = append(p.Errors, "collector fatal: "+d.FatalError)
	}

	p.Overall = overall
	switch {
	case s.Stale:
		p.OverallText = "Status data is stale"
	case overall == SevCritical:
		p.OverallText = "Attention required"
	case overall == SevWarn:
		p.OverallText = "Needs a look"
	case p.RAID.Syncing:
		p.OverallText = "Array rebuilding"
	default:
		p.OverallText = "All systems healthy"
	}
	return p
}

func buildRAID(r status.RAID) RAIDView {
	v := RAIDView{
		Present:     r.Present,
		Device:      r.Device,
		Title:       raidTitle(r.Level),
		State:       r.State,
		Protected:   r.Protected,
		SyncAction:  r.SyncAction,
		MismatchCnt: r.MismatchCnt,
		Error:       r.Error,
	}

	if !r.Present {
		v.Severity = SevCritical
		v.Headline = "Array not present"
		v.Detail = "No md array was found, so nothing on this host is mirrored."
		return v
	}

	switch r.Status {
	case "degraded":
		v.Severity = SevCritical
		v.Headline = "Array degraded"
		v.Detail = "A member has failed. Replace the drive before the second one fails — there is no redundancy left."
	case "syncing":
		v.Severity = SevInfo
		v.Syncing = true
		v.Headline = "Array rebuilding"
		// Deliberately explicit: an online-but-syncing array is easily mistaken
		// for a protected one, and it is not.
		v.Detail = "Both members are online, but the mirror is not yet complete. Data is not protected against a drive failure until this finishes."
	case "clean":
		v.Severity = SevOK
		v.Headline = "Array healthy"
		v.Detail = "Mirrored across two drives. Survives a single drive failure."
	default:
		v.Severity = SevWarn
		v.Headline = "Array state unknown"
		v.Detail = "Could not determine array state."
	}

	// mismatch_cnt is only meaningful after a check/scrub. Nonzero means the two
	// mirror halves disagreed, which warrants investigation but is not itself a
	// failure.
	if r.MismatchCnt > 0 {
		v.MismatchWarn = true
		v.Severity = maxSev(v.Severity, SevWarn)
	}

	if r.Resync != nil {
		v.SyncPercent = r.Resync.Percent
		v.SyncSpeed = formatBytes(r.Resync.SpeedBps) + "/s"
		if r.Resync.ETASeconds != nil {
			v.SyncETA = humanDuration(time.Duration(*r.Resync.ETASeconds) * time.Second)
		}
		switch r.SyncAction {
		case "recover":
			v.SyncLabel = "Rebuilding onto replacement drive"
		case "check":
			v.SyncLabel = "Scrubbing (consistency check)"
		case "resync":
			v.SyncLabel = "Initial sync"
		default:
			v.SyncLabel = strings.Title(r.SyncAction) //nolint:staticcheck
		}
	}

	for _, m := range r.Members {
		mv := MemberView{
			Device:  m.Device,
			Serial:  m.Serial,
			State:   m.State,
			Healthy: m.Healthy,
		}
		if !m.Healthy {
			mv.Severity = SevCritical
		}
		v.Members = append(v.Members, mv)
	}
	return v
}

func buildDrives(d *status.Document) []DriveView {
	out := make([]DriveView, 0, len(d.Drives))
	for _, dr := range d.Drives {
		v := DriveView{
			Device: dr.Device,
			Model:  orDash(dr.Model),
			Serial: orDash(dr.Serial),
			Note:   dr.Note,
			Error:  dr.Error,
		}

		switch {
		case dr.InRAID:
			v.Role = "RAID1 member"
		case dr.BootDevice:
			v.Role = "Boot device"
		default:
			v.Role = "Data"
		}

		switch dr.Health {
		case "ok":
			v.Severity = SevOK
			v.HealthText = "PASSED"
		case "failing":
			v.Severity = SevCritical
			v.HealthText = "FAILING"
		default:
			// Unknown is informational, not alarming: it means the enclosure
			// does not forward SMART, which is a known property of the boot
			// SSD's USB bridge.
			v.Severity = SevInfo
			v.HealthText = "SMART unavailable"
		}

		if dr.PowerOnHours != nil {
			years := float64(*dr.PowerOnHours) / 8766.0
			v.PowerOn = fmt.Sprintf("%s hrs (%.1f yr)", comma(int64(*dr.PowerOnHours)), years)
		} else {
			v.PowerOn = "—"
		}
		if dr.Capacity != nil {
			v.Capacity = formatBytes(*dr.Capacity)
		} else {
			v.Capacity = "—"
		}

		if dr.TempC != nil {
			v.TempC = fmt.Sprintf("%d°C", *dr.TempC)
			// Enterprise drives are rated to 60°C; warn with headroom.
			if *dr.TempC >= 50 {
				v.TempWarn = true
				v.Severity = maxSev(v.Severity, SevWarn)
			}
		} else {
			v.TempC = "—"
		}
		v.TempMinC = degOrDash(dr.TempMinC)
		v.TempMaxC = degOrDash(dr.TempMaxC)

		// Failure predictors: any nonzero value is prominently flagged.
		for _, key := range []string{"reallocated_sectors", "pending_sectors", "offline_uncorrectable"} {
			a, ok := dr.Attributes[key]
			if !ok {
				continue
			}
			av := AttrView{ID: a.ID, Name: a.Name, Label: prettyAttr(key), Raw: a.Raw, Bad: a.Raw > 0}
			if av.Bad {
				v.Severity = maxSev(v.Severity, SevCritical)
			}
			v.Predictors = append(v.Predictors, av)
		}

		if a, ok := dr.Attributes["crc_errors"]; ok {
			av := AttrView{ID: a.ID, Name: a.Name, Label: "CRC errors", Raw: a.Raw, Bad: a.Raw > 0}
			if av.Bad {
				// Cable/bridge problem, not a dying disk -- warn, never critical.
				v.Severity = maxSev(v.Severity, SevWarn)
			}
			v.CRC = &av
		}

		if dr.LastSelfTest != nil {
			t := dr.LastSelfTest
			v.SelfTest = fmt.Sprintf("%s — %s", t.Type, t.Status)
			if t.Passed != nil && !*t.Passed {
				v.Severity = maxSev(v.Severity, SevCritical)
			}
		} else {
			v.SelfTest = "No self-test recorded"
		}

		// USB link quality, keyed by disk name (sda -> /dev/sda).
		diskName := strings.TrimPrefix(dr.Device, "/dev/")
		if link, ok := d.USB[diskName]; ok {
			speed := "unknown"
			if link.SpeedMbps != nil {
				speed = fmt.Sprintf("%d Mb/s", *link.SpeedMbps)
			}
			v.LinkText = fmt.Sprintf("%s · %s", speed, orDash(link.Driver))
			v.LinkOK = link.Optimal
			// The boot SSD is knowingly on USB 2.0; do not flag it as a problem.
			if !link.Optimal && !dr.BootDevice {
				v.Severity = maxSev(v.Severity, SevWarn)
			}
		} else {
			v.LinkText = "—"
		}

		out = append(out, v)
	}

	// RAID members first, then data, then boot -- most important at the top.
	sort.SliceStable(out, func(i, j int) bool {
		return roleRank(out[i].Role) < roleRank(out[j].Role)
	})
	return out
}

func roleRank(role string) int {
	switch role {
	case "RAID1 member":
		return 0
	case "Data":
		return 1
	default:
		return 2
	}
}

func buildMounts(mounts []status.Mount) []MountView {
	out := make([]MountView, 0, len(mounts))
	for _, m := range mounts {
		v := MountView{
			Mount:    m.Mount,
			Mirrored: m.Mirrored,
			Percent:  m.PercentUsed,
			Error:    m.Error,
		}
		v.Label = m.Label
		if v.Label == "" {
			v.Label = mountLabel(m.Mount)
		}

		// The single most important distinction in this UI. media1/media2 have
		// no redundancy and no backup by deliberate design; the user must never
		// put irreplaceable data there believing it is protected.
		switch {
		case m.Mount == "/":
			v.Protection = "System"
		case m.Mirrored:
			v.Protection = "Mirrored"
		default:
			v.Protection = "No redundancy"
		}

		v.Used = formatBytes(m.UsedBytes)
		v.Total = formatBytes(m.TotalBytes)
		v.Available = formatBytes(m.AvailableBytes)
		v.PercentText = fmt.Sprintf("%.1f%%", m.PercentUsed)

		switch {
		case m.PercentUsed >= 95:
			v.Severity = SevCritical
			v.BarClass = "bar-critical"
		case m.PercentUsed >= 85:
			v.Severity = SevWarn
			v.BarClass = "bar-warn"
		default:
			v.Severity = SevOK
			v.BarClass = "bar-ok"
		}

		if m.TrashBytes > 0 {
			v.HasTrash = true
			v.Trash = formatBytes(m.TrashBytes)
		}
		if m.Error != "" {
			v.Severity = SevCritical
		}
		out = append(out, v)
	}
	return out
}

// mountLabel is the fallback when the collector sent no label.
func mountLabel(mount string) string {
	if mount == "/" {
		return "Boot"
	}
	if i := strings.LastIndex(mount, "/"); i >= 0 && i < len(mount)-1 {
		return mount[i+1:]
	}
	return mount
}

// raidTitle turns mdadm's level ("raid1") into a heading ("RAID 1 array").
func raidTitle(level string) string {
	if n, ok := strings.CutPrefix(strings.ToLower(level), "raid"); ok && n != "" {
		return "RAID " + n + " array"
	}
	return "RAID array"
}

func buildSystem(s status.System) SystemView {
	v := SystemView{ThrottleFlags: s.ThrottleFlags}

	if s.SoCTempC != nil {
		v.SoCTemp = fmt.Sprintf("%.1f°C", *s.SoCTempC)
		// Pi 5 soft-throttles at 80°C and hard-throttles at 85°C.
		switch {
		case *s.SoCTempC >= 80:
			v.SoCSeverity = SevCritical
		case *s.SoCTempC >= 70:
			v.SoCSeverity = SevWarn
		}
	} else {
		v.SoCTemp = "—"
	}

	switch {
	case s.Throttled == nil:
		v.Throttled = "unknown"
		v.ThrottleSev = SevInfo
	case *s.Throttled:
		v.Throttled = s.ThrottledHex
		// Distinguish "happening now" from "happened since boot": a past
		// under-voltage event is worth knowing but is not an active emergency.
		active := false
		for _, f := range s.ThrottleFlags {
			if strings.HasSuffix(f, "_now") {
				active = true
			}
		}
		if active {
			v.ThrottleSev = SevCritical
		} else {
			v.ThrottleSev = SevWarn
		}
	default:
		v.Throttled = "none (0x0)"
	}

	if s.USBEvents7d != nil {
		v.USBEvents = fmt.Sprintf("%d in 7 days", *s.USBEvents7d)
		// Leading indicator of power or bridge trouble on this USB-attached
		// array -- worth surfacing well before it becomes a drive dropout.
		switch {
		case *s.USBEvents7d >= 10:
			v.USBSeverity = SevCritical
		case *s.USBEvents7d > 0:
			v.USBSeverity = SevWarn
		}
	} else {
		v.USBEvents = "unavailable"
		v.USBSeverity = SevInfo
	}
	if !s.JournalPersistent {
		v.JournalNote = "Journal is volatile; USB event counts reset on reboot."
	}

	if s.UptimeSeconds != nil {
		v.Uptime = humanDuration(time.Duration(*s.UptimeSeconds) * time.Second)
	}
	if len(s.LoadAvg) == 3 {
		v.LoadAvg = fmt.Sprintf("%.2f · %.2f · %.2f", s.LoadAvg[0], s.LoadAvg[1], s.LoadAvg[2])
	}
	if s.MemTotalBytes != nil && s.MemAvailBytes != nil {
		used := *s.MemTotalBytes - *s.MemAvailBytes
		v.Memory = fmt.Sprintf("%s / %s", formatBytes(used), formatBytes(*s.MemTotalBytes))
	}
	return v
}

// --- formatting helpers ---

func formatBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit && exp < 5; n /= unit {
		div *= unit
		exp++
	}
	val := float64(b) / float64(div)
	suffix := []string{"KiB", "MiB", "GiB", "TiB", "PiB", "EiB"}[exp]
	if val >= 100 {
		return fmt.Sprintf("%.0f %s", val, suffix)
	}
	return fmt.Sprintf("%.1f %s", val, suffix)
}

func humanDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		h := int(d.Hours())
		m := int(d.Minutes()) % 60
		if m == 0 {
			return fmt.Sprintf("%dh", h)
		}
		return fmt.Sprintf("%dh %dm", h, m)
	default:
		days := int(d.Hours()) / 24
		h := int(d.Hours()) % 24
		if h == 0 {
			return fmt.Sprintf("%dd", days)
		}
		return fmt.Sprintf("%dd %dh", days, h)
	}
}

func comma(n int64) string {
	s := fmt.Sprintf("%d", n)
	if len(s) <= 3 {
		return s
	}
	var b strings.Builder
	pre := len(s) % 3
	if pre > 0 {
		b.WriteString(s[:pre])
	}
	for i := pre; i < len(s); i += 3 {
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}

func prettyAttr(key string) string {
	switch key {
	case "reallocated_sectors":
		return "Reallocated sectors"
	case "pending_sectors":
		return "Pending sectors"
	case "offline_uncorrectable":
		return "Offline uncorrectable"
	default:
		return key
	}
}

func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

func degOrDash(v *int) string {
	if v == nil {
		return "—"
	}
	return fmt.Sprintf("%d°C", *v)
}
