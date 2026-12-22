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
	MsgHostRefresh     = "host_refresh"
	MsgVMCreate        = "vm_create"
	MsgVMStart         = "vm_start"
	MsgVMStop          = "vm_stop"
	MsgVMResize        = "vm_resize"
	MsgVMDelete        = "vm_delete"
	MsgVMConsole       = "vm_console"
	MsgUpdatesInstall  = "updates_install"
	MsgLicenceRearm    = "licence_rearm"
	MsgHostReboot      = "host_reboot"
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
}

type HostCapacityVM struct {
	HVID        string `json:"hv_id"`
	Name        string `json:"name"`
	Notes       string `json:"notes"`
	State       string `json:"state"`
	VCPUs       int    `json:"vcpus"`
	StartupMB   int64  `json:"startup_mb"`
	AssignedMB  int64  `json:"assigned_mb"`
	LatticeVMID *int   `json:"lattice_vm_id"`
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
