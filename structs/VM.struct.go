package structs

import (
	"encoding/json"
	"time"
)

// VM is a Lattice-created VM on a server (APL-930).
type VM struct {
	ID               int             `json:"id"`
	ServerID         int             `json:"server_id"`
	WorkerID         *int            `json:"worker_id"`
	WorkerTokenID    *int            `json:"-"`
	Name             string          `json:"name"`
	Image            string          `json:"image"`
	VCPU             int             `json:"vcpu"`
	RAMMB            int64           `json:"ram_mb"`
	DiskGB           int64           `json:"disk_gb"`
	MAC              string          `json:"mac"`
	IP               *string         `json:"ip"`
	UnifiReservation *string         `json:"unifi_reservation"`
	HVID             *string         `json:"hv_id"`
	Status           string          `json:"status"`
	Step             *string         `json:"step"`
	Steps            json.RawMessage `json:"steps"`
	JobID            *string         `json:"job_id"`
	Attempt          int             `json:"attempt"`
	Error            *string         `json:"error"`
	Drift            *string         `json:"drift"`
	ConsoleTail      *string         `json:"console_tail"`
	PendingSpec      json.RawMessage `json:"pending_spec"`
	CreatedByUserID  *int            `json:"created_by_user_id"`
	CreatedByTokenID *int            `json:"created_by_token_id"`
	AgentSession     *string         `json:"agent_session"`
	Reason           *string         `json:"reason"`
	DestroyReason    *string         `json:"destroy_reason"`
	Ref              *string         `json:"ref"`
	PlanID           string          `json:"plan_id"`
	ProvisioningAt   *time.Time      `json:"provisioning_at"`
	OnlineAt         *time.Time      `json:"online_at"`
	DestroyedAt      *time.Time      `json:"destroyed_at"`
	FailedAt         *time.Time      `json:"failed_at"`
	// TokenRotation is the seed-token rotation after the runner joined:
	// pending, rotated, unsupported (the runner lacks token_rotate) or
	// failed (seed token still valid). Nil before the join.
	TokenRotation  *string    `json:"token_rotation"`
	TokenRotatedAt *time.Time `json:"token_rotated_at"`
	RotatedTokenID *int       `json:"-"`
	// Origin is created (Lattice built it) or adopted (an existing Hyper-V
	// VM Lattice marked lattice-vm:<id>, APL-1369): adopted VMs are never
	// resized, retried or destroyed, only started, stopped and released.
	Origin    string    `json:"origin"`
	UpdatedAt time.Time `json:"updated_at"`
	CreatedAt time.Time `json:"created_at"`
}

// VM statuses.
const (
	VM_PENDING      = "pending"
	VM_PROVISIONING = "provisioning"
	VM_ONLINE       = "online"
	VM_FAILED       = "failed"
	VM_STOPPED      = "stopped"
	VM_DESTROYING   = "destroying"
	VM_DESTROYED    = "destroyed"
)

// VM origins (vms.origin, migration 040).
const (
	VM_ORIGIN_CREATED = "created"
	VM_ORIGIN_ADOPTED = "adopted"
)

// Adopted reports whether Lattice adopted the VM rather than built it.
func (v *VM) Adopted() bool { return v.Origin == VM_ORIGIN_ADOPTED }

// VMHoldsCapacity reports whether a VM in this status still counts as
// allocated on its server.
func VMHoldsCapacity(status string) bool {
	return status != VM_DESTROYED
}

// VMPlan is a 10-minute placement reservation of a spec on a server.
type VMPlan struct {
	PlanID           string          `json:"plan_id"`
	SpecHash         string          `json:"spec_hash"`
	Spec             json.RawMessage `json:"spec"`
	ServerID         int             `json:"server_id"`
	Fit              string          `json:"fit"`
	CreatedByUserID  *int            `json:"created_by_user_id"`
	CreatedByTokenID *int            `json:"created_by_token_id"`
	ExpiresAt        time.Time       `json:"expires_at"`
	CreatedAt        time.Time       `json:"created_at"`
}
