package socket

import (
	"encoding/json"
	"fmt"
	"time"
)

// Host protocol (APL-921 / APL-923): lattice-api ⇄ lattice-host, the read-only
// Windows host agent. Mirrored field for field in lattice-host's protocol/
// package; change both sides together (and tell the other repo first).
//
// Envelope and IncomingMessage are the worker protocol's: same ids, same
// shape. Hosts dial GET /ws/host with X-Host-Token (or ?token= on the upgrade).

// Host -> API message types.
const (
	MsgHostRegistration = "host_registration"
	MsgHostMetrics      = "host_metrics"
	MsgHostInventory    = "host_inventory"
	MsgHostHealth       = "host_health"
	MsgHostUpdates      = "host_updates"
	MsgHostCapacity     = "host_capacity"
	MsgHostJobStatus    = "host_job_status"
)

// API -> host message types. Only host_refresh is sent in phase 1; the VM,
// update, licence and reboot commands are reserved for later phases. A host
// refuses a command for a module that is not in its writable_modules with a
// host_job_status failed, error HostErrModuleNotWritable.
const (
	MsgHostRefresh    = "host_refresh"
	MsgVMCreate       = "vm_create"
	MsgVMStart        = "vm_start"
	MsgVMStop         = "vm_stop"
	MsgVMResize       = "vm_resize"
	MsgVMDelete       = "vm_delete"
	MsgVMConsole      = "vm_console"
	MsgVMSeedDetach   = "vm_seed_detach"
	MsgVMAdopt        = "vm_adopt"   // APL-1369, lattice-host v0.0.17+
	MsgVMRelease      = "vm_release" // APL-1369, lattice-host v0.0.17+
	MsgUpdatesInstall = "updates_install"
	MsgLicenceRearm   = "licence_rearm"
	MsgHostReboot     = "host_reboot"
	MsgHostUpdate     = "host_update" // APL-1024, module agent.update
	MsgImageBuild     = "image_build" // APL-928, module images.build
)

// HostErrModuleNotWritable is host_job_status.error for a refused command.
const HostErrModuleNotWritable = "module_not_writable"

// HostRefreshTargets are the values host_refresh {what} accepts.
var HostRefreshTargets = []string{"inventory", "health", "updates", "capacity"}

// HostMaxMessageSize is /ws/host's read limit: inventory and metrics are far
// bigger than a worker heartbeat.
const HostMaxMessageSize = 1 << 20

// ---- Enrolment (REST) ----

// HostJoinRequest is POST /api/hosts/join's body.
type HostJoinRequest struct {
	JoinToken    string `json:"join_token"`
	Hostname     string `json:"hostname"`
	OSFamily     string `json:"os_family"`
	OSVersion    string `json:"os_version"`
	Hypervisor   string `json:"hypervisor"`
	AgentVersion string `json:"agent_version"`
}

// HostJoinResponse is POST /api/hosts/join's data.
type HostJoinResponse struct {
	ServerID  int    `json:"server_id"`
	HostToken string `json:"host_token"`
}

// ---- host -> API payloads ----

type HostRegistration struct {
	AgentVersion    string   `json:"agent_version"`
	Hostname        string   `json:"hostname"`
	OSFamily        string   `json:"os_family"`
	OSVersion       string   `json:"os_version"`
	Build           string   `json:"build"`
	UBR             int      `json:"ubr"`
	Edition         string   `json:"edition"`
	Hypervisor      string   `json:"hypervisor"`
	Capabilities    []string `json:"capabilities"`
	WritableModules []string `json:"writable_modules"`
}

type HostMetrics struct {
	TS        time.Time            `json:"ts"`
	CPU       HostMetricsCPU       `json:"cpu"`
	Memory    HostMetricsMemory    `json:"memory"`
	Disks     []HostMetricsDisk    `json:"disks"`
	Volumes   []HostVolumeSpace    `json:"volumes"`
	NICs      []HostMetricsNIC     `json:"nics"`
	VSwitches []HostMetricsVSwitch `json:"vswitches"`
	VMs       []HostMetricsVM      `json:"vms"`
	Agent     HostMetricsAgent     `json:"agent"`
}

type HostMetricsCPU struct {
	LPCount           int       `json:"lp_count"`
	TotalRunPct       float64   `json:"total_run_pct"`
	HypervisorRunPct  float64   `json:"hypervisor_run_pct"`
	ParentPct         float64   `json:"parent_pct"`
	WaitPerDispatchNs float64   `json:"wait_per_dispatch_ns"`
	PerLPPct          []float64 `json:"per_lp_pct"`
}

type HostMetricsMemory struct {
	TotalMB       int64 `json:"total_mb"`
	AvailableMB   int64 `json:"available_mb"`
	CommittedMB   int64 `json:"committed_mb"`
	HostReserveMB int64 `json:"host_reserve_mb"`
}

type HostMetricsDisk struct {
	Name           string  `json:"name"`
	ReadIOPS       float64 `json:"read_iops"`
	WriteIOPS      float64 `json:"write_iops"`
	ReadBps        float64 `json:"read_bps"`
	WriteBps       float64 `json:"write_bps"`
	ReadLatencyMs  float64 `json:"read_latency_ms"`
	WriteLatencyMs float64 `json:"write_latency_ms"`
	QueueLen       float64 `json:"queue_len"`
}

type HostVolumeSpace struct {
	Path       string `json:"path"`
	TotalBytes int64  `json:"total_bytes"`
	FreeBytes  int64  `json:"free_bytes"`
}

type HostMetricsNIC struct {
	Name      string  `json:"name"`
	RxBps     float64 `json:"rx_bps"`
	TxBps     float64 `json:"tx_bps"`
	Errors    int64   `json:"errors"`
	Drops     int64   `json:"drops"`
	LinkUp    bool    `json:"link_up"`
	SpeedMbps int64   `json:"speed_mbps"`
}

type HostMetricsVSwitch struct {
	Name  string  `json:"name"`
	RxBps float64 `json:"rx_bps"`
	TxBps float64 `json:"tx_bps"`
}

type HostMetricsVM struct {
	HVID          string              `json:"hv_id"`
	Name          string              `json:"name"`
	State         string              `json:"state"`
	VCPUs         int                 `json:"vcpus"`
	CPUGuestPct   float64             `json:"cpu_guest_pct"`
	MemAssignedMB int64               `json:"mem_assigned_mb"`
	MemDemandMB   int64               `json:"mem_demand_mb"`
	MemPressure   float64             `json:"mem_pressure"`
	Disks         []HostMetricsVMDisk `json:"disks"`
	NICs          []HostMetricsVMNIC  `json:"nics"`
}

type HostMetricsVMDisk struct {
	Path      string  `json:"path"`
	ReadIOPS  float64 `json:"read_iops"`
	WriteIOPS float64 `json:"write_iops"`
	ReadBps   float64 `json:"read_bps"`
	WriteBps  float64 `json:"write_bps"`
	SizeBytes int64   `json:"size_bytes"`
	MaxBytes  int64   `json:"max_bytes"`
}

type HostMetricsVMNIC struct {
	MAC   string  `json:"mac"`
	RxBps float64 `json:"rx_bps"`
	TxBps float64 `json:"tx_bps"`
}

type HostMetricsAgent struct {
	CPUPct float64 `json:"cpu_pct"`
	RSSMB  float64 `json:"rss_mb"`
}

// HostInventory is stored whole (server_inventory.data); its sub-objects are
// kept as raw JSON so a newer agent's extra fields are never dropped.
type HostInventory struct {
	System    json.RawMessage `json:"system"`
	CPU       json.RawMessage `json:"cpu"`
	Memory    json.RawMessage `json:"memory"`
	Disks     json.RawMessage `json:"disks"`
	Volumes   json.RawMessage `json:"volumes"`
	NICs      json.RawMessage `json:"nics"`
	VSwitches json.RawMessage `json:"vswitches"`
	OS        json.RawMessage `json:"os"`
	HyperV    json.RawMessage `json:"hyperv"`
}

// HostHealthStatus values.
const (
	HostHealthOK      = "ok"
	HostHealthWarn    = "warn"
	HostHealthCrit    = "crit"
	HostHealthUnknown = "unknown"
)

type HostHealth struct {
	Checks []HostHealthCheck `json:"checks"`
}

type HostHealthCheck struct {
	Key        string          `json:"key"`
	Status     string          `json:"status"`
	Summary    string          `json:"summary"`
	Evidence   json.RawMessage `json:"evidence"`
	ObservedAt time.Time       `json:"observed_at"`
}

type HostUpdates struct {
	CheckedAt          time.Time           `json:"checked_at"`
	CheckOK            bool                `json:"check_ok"`
	CheckError         string              `json:"check_error"`
	Source             string              `json:"source"`
	Pending            []HostPendingUpdate `json:"pending"`
	History            []HostUpdateHistory `json:"history"`
	RebootPending      bool                `json:"reboot_pending"`
	RebootPendingSince *time.Time          `json:"reboot_pending_since"`
	RebootReasons      []string            `json:"reboot_reasons"`
	Licence            json.RawMessage     `json:"licence"`
	Defender           json.RawMessage     `json:"defender"`
}

type HostPendingUpdate struct {
	ID             string     `json:"id"`
	Title          string     `json:"title"`
	Classification string     `json:"classification"`
	Severity       string     `json:"severity"`
	SizeBytes      int64      `json:"size_bytes"`
	ReleasedAt     *time.Time `json:"released_at"`
	RebootRequired bool       `json:"reboot_required"`
}

type HostUpdateHistory struct {
	ID          string     `json:"id"`
	Title       string     `json:"title"`
	Result      string     `json:"result"` // succeeded | failed | aborted
	HResult     string     `json:"hresult"`
	InstalledAt *time.Time `json:"installed_at"`
}

type HostCapacity struct {
	LogicalProcessors int               `json:"logical_processors"`
	MemoryTotalMB     int64             `json:"memory_total_mb"`
	VMs               []HostCapacityVM  `json:"vms"`
	Storage           []HostVolumeSpace `json:"storage"`
	VSwitches         json.RawMessage   `json:"vswitches"`
	Images            []HostImage       `json:"images"`
	// MaintHelper says how windows.* maintenance can run (APL-931,
	// lattice-host v0.0.15+; "" from older agents): not_needed (the agent
	// is elevated), present (the LatticeHostMaint SYSTEM helper task is
	// installed) or missing (updates_install, licence_rearm and host_reboot
	// fail with maint_helper_missing). MaintHelperVersion is the release of
	// the helper's protected copy (C:\Program Files\Lattice Host Maint) when
	// present; the agent updates it to its own after it starts.
	MaintHelper        string `json:"maint_helper,omitempty"`
	MaintHelperVersion string `json:"maint_helper_version,omitempty"`
}

// Values of HostCapacity.MaintHelper.
const (
	MaintHelperNotNeeded = "not_needed"
	MaintHelperPresent   = "present"
	MaintHelperMissing   = "missing"
)

type HostCapacityVM struct {
	HVID        string `json:"hv_id"`
	Name        string `json:"name"`
	Notes       string `json:"notes"`
	State       string `json:"state"`
	VCPUs       int    `json:"vcpus"`
	StartupMB   int64  `json:"startup_mb"`
	AssignedMB  int64  `json:"assigned_mb"`
	LatticeVMID *int   `json:"lattice_vm_id"`
	// IPs are the guest's addresses (Hyper-V KVP) and MACs its NICs'
	// addresses, when the agent reports them (APL-1369; absent from older
	// agents). Adopt matches a worker by IP and takes the MAC from them.
	IPs  []string `json:"ips,omitempty"`
	MACs []string `json:"macs,omitempty"`
}

type HostImage struct {
	Name      string     `json:"name"`
	OS        string     `json:"os"`
	Version   string     `json:"version"`
	Path      string     `json:"path"`
	SHA256    string     `json:"sha256"`
	SizeBytes int64      `json:"size_bytes"`
	BuiltAt   *time.Time `json:"built_at"`
}

type HostJobStatus struct {
	JobID  string          `json:"job_id"`
	Kind   string          `json:"kind"`
	Step   string          `json:"step"`
	Status string          `json:"status"` // running | succeeded | failed
	Error  string          `json:"error"`
	Detail json.RawMessage `json:"detail"`
}

// ---- API -> host payloads ----

type HostRefresh struct {
	What string `json:"what"`
}

// ---- Hyper-V write commands (APL-930). Mirrors lattice-host protocol/:
// sent only to hosts with "hyperv" in writable_modules; the host touches only
// VMs whose Notes carry "lattice-vm:<lattice_vm_id>". Every command reports
// host_job_status (running per step, then succeeded or failed) echoing job_id.

// VMCreate is vm_create. Idempotent on LatticeVMID on the host.
type VMCreate struct {
	JobID         string `json:"job_id"`
	LatticeVMID   int64  `json:"lattice_vm_id"`
	Name          string `json:"name"`
	VCPUs         int    `json:"vcpus"`
	RAMMB         int64  `json:"ram_mb"`
	DiskGB        int64  `json:"disk_gb"`
	Image         string `json:"image"`
	VSwitch       string `json:"vswitch"`
	MAC           string `json:"mac"`
	VLANID        *int   `json:"vlan_id,omitempty"`
	StoragePath   string `json:"storage_path,omitempty"`
	Seed          VMSeed `json:"seed"`
	KeepOnFailure *bool  `json:"keep_on_failure,omitempty"`
	StartDelayS   int    `json:"start_delay_s,omitempty"`
}

// VMSeed is the NoCloud data. user_data carries the worker token: never log
// or store it.
type VMSeed struct {
	UserData      string `json:"user_data"`
	MetaData      string `json:"meta_data"`
	NetworkConfig string `json:"network_config,omitempty"`
}

// VMRef is vm_start, vm_delete and vm_seed_detach.
type VMRef struct {
	JobID       string `json:"job_id"`
	LatticeVMID int64  `json:"lattice_vm_id"`
}

type VMStop struct {
	JobID       string `json:"job_id"`
	LatticeVMID int64  `json:"lattice_vm_id"`
	TimeoutS    int    `json:"timeout_s,omitempty"`
	Force       bool   `json:"force,omitempty"`
}

type VMResize struct {
	JobID       string `json:"job_id"`
	LatticeVMID int64  `json:"lattice_vm_id"`
	VCPUs       *int   `json:"vcpus,omitempty"`
	RAMMB       *int64 `json:"ram_mb,omitempty"`
	DiskGB      *int64 `json:"disk_gb,omitempty"`
	TimeoutS    int    `json:"timeout_s,omitempty"`
}

// VMAdopt is vm_adopt and vm_release (APL-1369): they change only the Notes
// of the VM with Hyper-V id HVID. vm_adopt adds lattice-vm:<lattice_vm_id>
// (detail {hv_id, vm_name, state, already_adopted}; another id's marker
// fails vm_already_adopted with detail.other_lattice_vm_id); vm_release
// removes exactly that marker (detail {hv_id, vm_name, state, released}).
// Both fail vm_not_found when no VM has that id.
type VMAdopt struct {
	JobID       string `json:"job_id"`
	HVID        string `json:"hv_id"`
	LatticeVMID int64  `json:"lattice_vm_id"`
}

// VMConsole is vm_console; the answer is a succeeded host_job_status with
// detail {lines, truncated}.
type VMConsole struct {
	JobID       string `json:"job_id"`
	LatticeVMID int64  `json:"lattice_vm_id"`
	Lines       int    `json:"lines,omitempty"`
}

// ---- Windows maintenance commands (APL-931). Mirrors lattice-host
// protocol/: each needs its own module in writable_modules; one maintenance
// command runs at a time on a host (vm_busy otherwise).

// Modules the maintenance commands need writable.
const (
	HostModuleWindowsUpdates = "windows.updates"
	HostModuleWindowsLicence = "windows.licence"
	HostModuleWindowsReboot  = "windows.reboot"
)

// UpdatesInstall is updates_install. It never reboots: detail.reboot_required
// tells the API to send host_reboot. Empty IDs installs every pending
// software update.
type UpdatesInstall struct {
	JobID string   `json:"job_id"`
	IDs   []string `json:"ids,omitempty"`
}

// UpdatesInstallResult is updates_install's detail.
type UpdatesInstallResult struct {
	RebootRequired     bool              `json:"reboot_required"`
	Installed          []UpdateJobResult `json:"installed"`
	Failed             []UpdateJobResult `json:"failed"`
	SkippedInteractive []string          `json:"skipped_interactive"`
	NotPending         []string          `json:"not_pending"`
}

type UpdateJobResult struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Result  string `json:"result"`
	HResult string `json:"hresult"`
}

// LicenceRearm is licence_rearm; it takes effect after host_reboot.
type LicenceRearm struct {
	JobID string `json:"job_id"`
}

// HostReboot is host_reboot: refused with vms_running while a lattice-vm VM
// is not Off unless AllowRunningVMs. Succeeds once the restart is scheduled.
type HostReboot struct {
	JobID           string `json:"job_id"`
	Reason          string `json:"reason"`
	DelayS          int    `json:"delay_s,omitempty"`
	AllowRunningVMs bool   `json:"allow_running_vms,omitempty"`
}

// HostLicence is host_updates.licence.
type HostLicence struct {
	Name            string     `json:"name"`
	Status          string     `json:"status"`
	Eval            bool       `json:"eval"`
	ExpiresAt       *time.Time `json:"expires_at"`
	RearmsRemaining *int       `json:"rearms_remaining"`
}

// ---- Agent self-update (APL-1024, lattice-host selfupdate/) ----

// HostModuleAgentUpdate is host_update's writable module.
const HostModuleAgentUpdate = "agent.update"

// HostUpdate is host_update: replace lattice-host with release Version
// (vX.Y.Z, downloaded from GitHub release assets) and restart through the
// SCM's recovery actions. The same version succeeds at once (detail.noop);
// an older one fails downgrade_refused unless AllowDowngrade. Progress is
// host_job_status running with step downloading, verifying, swapping,
// restarting. The final succeeded (step restarting, detail {version,
// from_version, starts}) comes from the NEW process once it is connected;
// failed update_rolled_back comes from the old one, restored, when the new
// binary crashed twice or did not connect within 5 minutes of the swap.
type HostUpdate struct {
	JobID          string `json:"job_id"`
	Version        string `json:"version"`
	AllowDowngrade bool   `json:"allow_downgrade,omitempty"`
}

// host_update steps.
const (
	HostStepDownloading = "downloading"
	HostStepVerifying   = "verifying"
	HostStepSwapping    = "swapping"
	HostStepRestarting  = "restarting"
)

// host_update errors in host_job_status.error (besides bad_request, vm_busy
// and module_not_writable).
const (
	HostErrUpdateRolledBack      = "update_rolled_back"
	HostErrUpdateInterrupted     = "update_interrupted"
	HostErrChecksumMismatch      = "checksum_mismatch"
	HostErrVersionMismatch       = "version_mismatch"
	HostErrDowngradeRefused      = "downgrade_refused"
	HostErrInstallDirNotWritable = "install_dir_not_writable"
	HostErrRestartNotArmed       = "restart_not_armed"
	HostErrNotAService           = "not_a_service"
	HostErrSwapFailed            = "swap_failed"
)

// ---- Golden-image build (APL-928, lattice-host imagebuild/) ----

// HostModuleImagesBuild is image_build's writable module.
const HostModuleImagesBuild = "images.build"

// ImageBuild is image_build: rebuild a golden image on the host from
// Ubuntu's cloud image and register it. Image is "ubuntu-2404" (the only
// one); RunnerRef "latest" (the default) or vX.Y.Z. Progress is
// host_job_status running, step build, detail {line, minutes, state} at
// most every 15 s; succeeded carries {image, version, build_dir,
// runner_ref, minutes}; failed image_build_failed carries {message,
// console: the last 40 build-VM console lines, redacted}. One build or
// Windows maintenance command at a time (vm_busy).
type ImageBuild struct {
	JobID     string `json:"job_id"`
	Image     string `json:"image"`
	RunnerRef string `json:"runner_ref,omitempty"`
}

// image_build step and error.
const (
	HostStepBuild           = "build"
	HostErrImageBuildFailed = "image_build_failed"
)

// Maintenance errors in host_job_status.error.
const (
	HostErrLicenceNotEval = "licence_not_eval"
	HostErrNoRearms       = "no_rearms_left"
	HostErrVMsRunning     = "vms_running"
	HostErrNothingToApply = "nothing_to_install"
	// HostErrMaintHelperMissing: the agent is not elevated and the SYSTEM
	// maintenance helper is not installed (APL-931), so updates_install,
	// licence_rearm and host_reboot cannot run.
	HostErrMaintHelperMissing = "maint_helper_missing"
)

// VMCreateResult is vm_create's succeeded detail.
type VMCreateResult struct {
	HVID    string `json:"hv_id"`
	VMName  string `json:"vm_name"`
	MAC     string `json:"mac"`
	VHDPath string `json:"vhd_path"`
	Dir     string `json:"dir"`
}

// VMConsoleResult is vm_console's succeeded detail.
type VMConsoleResult struct {
	Lines     []string `json:"lines"`
	Truncated bool     `json:"truncated"`
}

// vm_create steps, in order.
var VMCreateSteps = []string{"clone_image", "resize_disk", "seed_iso", "new_vm", "configure", "start"}

// host_job_status errors for VM commands, besides module_not_writable.
const (
	VMErrBadRequest = "bad_request"
	VMErrNotManaged = "vm_not_managed"
	VMErrNotFound   = "vm_not_found"
	VMErrNoImage    = "image_not_found"
	VMErrStepFailed = "step_failed"
	VMErrBusy       = "vm_busy"
	// VMErrAlreadyAdopted: vm_adopt found another Lattice id's marker.
	VMErrAlreadyAdopted = "vm_already_adopted"
)

// DecodeHostPayload decodes msg's payload into v (a pointer to one of the
// payload structs above). It reads the raw frame, so json.RawMessage fields
// keep their bytes exactly.
func DecodeHostPayload(msg IncomingMessage, v any) error {
	var frame struct {
		Payload json.RawMessage `json:"payload"`
	}
	if len(msg.Raw) > 0 {
		if err := json.Unmarshal(msg.Raw, &frame); err != nil {
			return fmt.Errorf("decode %s frame: %w", msg.Type, err)
		}
	} else if msg.Payload != nil {
		b, err := json.Marshal(msg.Payload)
		if err != nil {
			return fmt.Errorf("re-encode %s payload: %w", msg.Type, err)
		}
		frame.Payload = b
	}
	if len(frame.Payload) == 0 || string(frame.Payload) == "null" {
		return fmt.Errorf("%s: empty payload", msg.Type)
	}
	if err := json.Unmarshal(frame.Payload, v); err != nil {
		return fmt.Errorf("decode %s payload: %w", msg.Type, err)
	}
	return nil
}
