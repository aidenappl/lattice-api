package structs

import (
	"encoding/json"
	"time"
)

// Server is a physical host running lattice-host (APL-923).
type Server struct {
	ID                       int             `json:"id"`
	Name                     string          `json:"name"`
	Hostname                 string          `json:"hostname"`
	OSFamily                 *string         `json:"os_family"`
	OSVersion                *string         `json:"os_version"`
	Build                    *string         `json:"build"`
	UBR                      *int            `json:"ubr"`
	Edition                  *string         `json:"edition"`
	Hypervisor               *string         `json:"hypervisor"`
	AgentVersion             *string         `json:"agent_version"`
	Capabilities             json.RawMessage `json:"capabilities"`
	WritableModules          json.RawMessage `json:"writable_modules"`
	Status                   string          `json:"status"`
	LastSeenAt               *time.Time      `json:"last_seen_at"`
	CPUOvercommitRatio       float64         `json:"cpu_overcommit_ratio"`
	RAMReserveMB             int             `json:"ram_reserve_mb"`
	VMStoragePath            *string         `json:"vm_storage_path"`
	VMVSwitch                *string         `json:"vm_vswitch"`
	MaintenanceUntil         *time.Time      `json:"maintenance_until"`
	AgentProvisioningEnabled bool            `json:"agent_provisioning_enabled"`
	// AgentOutdatedSince: first seen behind the latest lattice-host release
	// (APL-1024); nil while current or unknown.
	AgentOutdatedSince *time.Time `json:"agent_outdated_since"`
	// MaintHelper is how windows.* maintenance can run on the host
	// (APL-931, host_capacity): not_needed, present or missing; nil until
	// an agent that reports it (v0.0.15+) does. MaintHelperVersion is the
	// release of the SYSTEM helper's protected copy.
	MaintHelper        *string   `json:"maint_helper"`
	MaintHelperVersion *string   `json:"maint_helper_version"`
	UpdatedAt          time.Time `json:"updated_at"`
	CreatedAt          time.Time `json:"created_at"`
}

// Server status values.
const (
	SERVER_STATUS_ONLINE  = "online"
	SERVER_STATUS_OFFLINE = "offline"
)

// HostToken is a server's long-lived credential (hash only).
type HostToken struct {
	ID         int        `json:"id"`
	ServerID   int        `json:"server_id"`
	TokenHash  string     `json:"-"`
	Active     bool       `json:"active"`
	LastUsedAt *time.Time `json:"last_used_at"`
	CreatedAt  time.Time  `json:"created_at"`
}

// HostJoinToken is a single-use enrolment token (hash only).
type HostJoinToken struct {
	ID        int        `json:"id"`
	TokenHash string     `json:"-"`
	CreatedBy *int       `json:"created_by"`
	ExpiresAt time.Time  `json:"expires_at"`
	UsedAt    *time.Time `json:"used_at"`
	ServerID  *int       `json:"server_id"`
	CreatedAt time.Time  `json:"created_at"`
}

// ServerSnapshot is a stored latest JSON document (inventory, capacity).
type ServerSnapshot struct {
	ServerID    int             `json:"server_id"`
	Data        json.RawMessage `json:"data"`
	CollectedAt time.Time       `json:"collected_at"`
}

// ServerHealthCheck is the latest result of one health check.
type ServerHealthCheck struct {
	Key        string          `json:"key"`
	Status     string          `json:"status"`
	Summary    *string         `json:"summary"`
	Evidence   json.RawMessage `json:"evidence"`
	ObservedAt time.Time       `json:"observed_at"`
}

// ServerUpdate is one pending or historical update for a server or worker.
type ServerUpdate struct {
	ID             int64      `json:"id"`
	ServerID       *int       `json:"server_id"`
	WorkerID       *int       `json:"worker_id"`
	Source         string     `json:"source"`
	UpdateID       string     `json:"update_id"`
	Title          *string    `json:"title"`
	Classification *string    `json:"classification"`
	Severity       *string    `json:"severity"`
	SizeBytes      *int64     `json:"size_bytes"`
	ReleasedAt     *time.Time `json:"released_at"`
	RebootRequired bool       `json:"reboot_required"`
	State          string     `json:"state"`
	HResult        *string    `json:"hresult"`
	InstalledAt    *time.Time `json:"installed_at"`
	FirstSeenAt    time.Time  `json:"first_seen_at"`
}

// Update states.
const (
	UPDATE_STATE_PENDING   = "pending"
	UPDATE_STATE_INSTALLED = "installed"
	UPDATE_STATE_FAILED    = "failed"
)

// ServerUpdateStatus is the latest update check for a server or worker.
type ServerUpdateStatus struct {
	ServerID           *int            `json:"server_id"`
	WorkerID           *int            `json:"worker_id"`
	CheckedAt          *time.Time      `json:"checked_at"`
	CheckOK            bool            `json:"check_ok"`
	CheckError         *string         `json:"check_error"`
	RebootPending      bool            `json:"reboot_pending"`
	RebootPendingSince *time.Time      `json:"reboot_pending_since"`
	RebootReasons      json.RawMessage `json:"reboot_reasons"`
	Licence            json.RawMessage `json:"licence"`
	Defender           json.RawMessage `json:"defender"`
	LastUpgradeAt      *time.Time      `json:"last_upgrade_at"`
	UpdatedAt          time.Time       `json:"updated_at"`
}

// ServerVM is a VM the host reported in its last capacity report.
type ServerVM struct {
	HVID        string  `json:"hv_id"`
	Name        string  `json:"name"`
	State       *string `json:"state"`
	VCPUs       int     `json:"vcpus"`
	StartupMB   int64   `json:"startup_mb"`
	AssignedMB  int64   `json:"assigned_mb"`
	LatticeVMID *int    `json:"lattice_vm_id"`
	Managed     bool    `json:"managed"`
	// IPs (guest addresses) and MACs (aa:bb:cc:dd:ee:ff) as the host last
	// reported them; nil when its agent doesn't report them (APL-1369).
	IPs        []string  `json:"ips"`
	MACs       []string  `json:"macs"`
	ObservedAt time.Time `json:"observed_at"`
}

// ServerImage is a golden image a host reported in its last host_capacity
// (APL-1017).
type ServerImage struct {
	Name       string     `json:"name"`
	Version    string     `json:"version"`
	OS         *string    `json:"os"`
	Path       *string    `json:"path"`
	SHA256     *string    `json:"sha256"`
	SizeBytes  int64      `json:"size_bytes"`
	BuiltAt    *time.Time `json:"built_at"`
	ObservedAt time.Time  `json:"observed_at"`
}
