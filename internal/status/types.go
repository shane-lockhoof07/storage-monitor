// Package status models the document the host collector sends, and keeps the
// latest one in memory.
//
// The app never shells out to smartctl or mdadm itself: it runs unprivileged in
// a container, and a collector running as root on the host posts this document
// to the ingest endpoint.
package status

// SchemaVersion is the collector document version this build understands.
// Version 2 added raid.device, raid.level and capacity[].label.
const SchemaVersion = 2

// Document is the collector's report. The collector gathers a fresh one every
// 5 minutes and re-sends the latest every 30 seconds.
type Document struct {
	SchemaVersion int      `json:"schema_version"`
	GeneratedAt   int64    `json:"generated_at"`
	GeneratedISO  string   `json:"generated_at_iso"`
	Hostname      string   `json:"hostname"`
	Errors        []string `json:"errors"`
	FatalError    string   `json:"fatal_error,omitempty"`

	RAID       RAID            `json:"raid"`
	Drives     []Drive         `json:"drives"`
	Capacity   []Mount         `json:"capacity"`
	USB        map[string]Link `json:"usb"`
	System     System          `json:"system"`
	CollectSec float64         `json:"collection_seconds"`
}

// RAID describes the md array (md0 on a typical host).
//
// Status is a three-state field rather than a boolean because "resyncing" is
// neither healthy nor broken: the array is online and serving reads, but it is
// not yet redundant, so a second drive failure during the window is fatal.
// Protected is the field the UI should use when telling the user whether their
// data currently survives a disk failure.
type RAID struct {
	Present   bool   `json:"present"`
	Error     string `json:"error"`
	Device    string `json:"device"` // e.g. /dev/md0
	Level     string `json:"level"`  // e.g. raid1
	State     string `json:"state"`
	Status    string `json:"status"`    // clean | syncing | degraded | unknown
	Protected bool   `json:"protected"` // survives one drive loss right now
	Healthy   bool   `json:"healthy"`   // not degraded (may still be syncing)

	SyncAction  string `json:"sync_action"`
	MismatchCnt int    `json:"mismatch_cnt"`
	Degraded    int    `json:"degraded_count"`
	UUID        string `json:"uuid"`

	RaidDevices    *int `json:"raid_devices"`
	ActiveDevices  *int `json:"active_devices"`
	WorkingDevices *int `json:"working_devices"`
	FailedDevices  *int `json:"failed_devices"`
	SpareDevices   *int `json:"spare_devices"`

	Resync  *Resync      `json:"resync"`
	Members []RAIDMember `json:"members"`
}

// Resync carries rebuild/scrub progress. Nil when the array is idle.
type Resync struct {
	Percent    float64 `json:"percent"`
	DoneBytes  int64   `json:"done_bytes"`
	TotalBytes int64   `json:"total_bytes"`
	SpeedBps   int64   `json:"speed_bytes_per_sec"`
	ETASeconds *int    `json:"eta_seconds"`
}

// RAIDMember is one disk in the array. Serial is the stable identity; Device
// letters can change across reboots and must never be used as a key.
type RAIDMember struct {
	Number     int    `json:"number"`
	RaidDevice int    `json:"raid_device"`
	State      string `json:"state"`
	Device     string `json:"device"`
	Disk       string `json:"disk"`
	Serial     string `json:"serial"`
	Healthy    bool   `json:"healthy"`
}

// Drive is per-disk SMART data.
type Drive struct {
	Device     string `json:"device"`
	DeviceType string `json:"device_type"`
	Error      string `json:"error"`
	Note       string `json:"note"`

	Model    string `json:"model"`
	Serial   string `json:"serial"`
	Firmware string `json:"firmware"`
	Capacity *int64 `json:"capacity_bytes"`
	RPM      *int   `json:"rotation_rate"`

	PowerOnHours *int `json:"power_on_hours"`
	PowerCycles  *int `json:"power_cycles"`

	// Health is ok | failing | unknown. "unknown" means the USB bridge does not
	// forward SMART, which is an enclosure limitation rather than a bad disk --
	// rendering it as a failure would cry wolf.
	Health         string `json:"health"`
	Healthy        bool   `json:"healthy"`
	Passed         *bool  `json:"passed"`
	SMARTAvailable bool   `json:"smart_available"`

	TempC    *int `json:"temperature_c"`
	TempMinC *int `json:"temperature_min_c"`
	TempMaxC *int `json:"temperature_max_c"`

	Attributes map[string]Attribute `json:"attributes"`
	// Flagged holds nonzero 5/197/198 -- genuine failure predictors.
	Flagged []string `json:"flagged_attributes"`
	// LinkFlagged holds nonzero 199 (CRC), which indicates a cable or USB
	// bridge problem, NOT a dying drive. Kept separate so the UI can say so.
	LinkFlagged  []string  `json:"link_flagged_attributes"`
	LastSelfTest *SelfTest `json:"last_self_test"`

	InRAID     bool `json:"in_raid"`
	BootDevice bool `json:"boot_device"`
}

// Attribute is one SMART attribute. Raw is the vendor value; Normalized counts
// down toward Threshold as the drive wears.
type Attribute struct {
	ID         int    `json:"id"`
	Name       string `json:"name"`
	Raw        int64  `json:"raw"`
	Normalized int    `json:"normalized"`
	Threshold  int    `json:"threshold"`
}

// SelfTest is the most recent SMART self-test result.
type SelfTest struct {
	Type          string `json:"type"`
	Status        string `json:"status"`
	Passed        *bool  `json:"passed"`
	LifetimeHours *int   `json:"lifetime_hours"`
}

// Mount is filesystem capacity for one mount point.
//
// Mirrored drives the most important visual distinction in the UI: a mount on
// the md array survives a disk failure; a mount on a single disk does not. A
// user must never mistake one for the other.
type Mount struct {
	Mount    string `json:"mount"`
	Label    string `json:"label"`
	Mirrored bool   `json:"mirrored"`
	Error    string `json:"error"`

	TotalBytes     int64   `json:"total_bytes"`
	UsedBytes      int64   `json:"used_bytes"`
	AvailableBytes int64   `json:"available_bytes"`
	PercentUsed    float64 `json:"percent_used"`
	Warn           bool    `json:"warn"`
	// TrashBytes counts .trash/ contents. Deleted files still occupy the
	// filesystem until trash is emptied, so this must be visible or "I deleted
	// 200GB and nothing freed up" looks like a bug.
	TrashBytes int64 `json:"trash_bytes"`
}

// Link is the USB attachment for one disk. The data drives should report
// 5000 Mb/s on the uas driver; the boot SSD is knowingly USB 2.0 / usb-storage.
type Link struct {
	Driver    string `json:"driver"`
	SpeedMbps *int   `json:"speed_mbps"`
	Error     string `json:"error"`
	Optimal   bool   `json:"optimal"`
}

// System is host-level health.
type System struct {
	SoCTempC      *float64 `json:"soc_temp_c"`
	ThrottledHex  string   `json:"throttled_hex"`
	Throttled     *bool    `json:"throttled"`
	ThrottleFlags []string `json:"throttle_flags"`

	// USBEvents7d counts resets/disconnects in the kernel log over 7 days. A
	// rising count is a leading indicator of power or bridge trouble on a
	// USB-attached array. Nil if the journal could not be read.
	USBEvents7d       *int `json:"usb_events_7d"`
	JournalPersistent bool `json:"journal_persistent"`

	UptimeSeconds *int64    `json:"uptime_seconds"`
	LoadAvg       []float64 `json:"load_avg"`
	MemTotalBytes *int64    `json:"memory_total_bytes"`
	MemAvailBytes *int64    `json:"memory_available_bytes"`
}
