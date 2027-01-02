package query

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/structs"
)

// VMs and VM plans (APL-930).

const vmColumns = `id, server_id, worker_id, worker_token_id, name, image, vcpu, ram_mb, disk_gb, mac, ip,
	unifi_reservation, hv_id, status, step, steps, job_id, attempt, error, drift, console_tail, pending_spec,
	created_by_user_id, created_by_token_id, agent_session, reason, ref, plan_id, provisioning_at, online_at,
	destroyed_at, failed_at, destroy_reason, token_rotation, token_rotated_at, rotated_token_id, origin, updated_at, created_at`

func scanVM(row scanner) (*structs.VM, error) {
	var v structs.VM
	var steps, pending []byte
	err := row.Scan(&v.ID, &v.ServerID, &v.WorkerID, &v.WorkerTokenID, &v.Name, &v.Image, &v.VCPU, &v.RAMMB,
		&v.DiskGB, &v.MAC, &v.IP, &v.UnifiReservation, &v.HVID, &v.Status, &v.Step, &steps, &v.JobID,
		&v.Attempt, &v.Error, &v.Drift, &v.ConsoleTail, &pending, &v.CreatedByUserID, &v.CreatedByTokenID,
		&v.AgentSession, &v.Reason, &v.Ref, &v.PlanID, &v.ProvisioningAt, &v.OnlineAt, &v.DestroyedAt, &v.FailedAt,
		&v.DestroyReason, &v.TokenRotation, &v.TokenRotatedAt, &v.RotatedTokenID, &v.Origin, &v.UpdatedAt, &v.CreatedAt)
	if err != nil {
		return nil, err
	}
	v.Steps, v.PendingSpec = rawJSON(steps), rawJSON(pending)
	return &v, nil
}

func getVM(engine db.Queryable, where string, args ...any) (*structs.VM, error) {
	v, err := scanVM(engine.QueryRow("SELECT "+vmColumns+" FROM vms WHERE "+where, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return v, err
}

func GetVM(engine db.Queryable, id int) (*structs.VM, error) { return getVM(engine, "id = ?", id) }

func GetVMByPlan(engine db.Queryable, planID string) (*structs.VM, error) {
	return getVM(engine, "plan_id = ?", planID)
}

func GetVMByJob(engine db.Queryable, jobID string) (*structs.VM, error) {
	return getVM(engine, "job_id = ?", jobID)
}

// GetJoiningVMByWorker is the not-yet-joined VM bound to a worker: a first
// registration on its token makes it online. The join timeout revokes the
// token, so a failed VM cannot join late; retry mints a new one.
// GetVMRotatingToToken is the live VM on a worker whose seed-token rotation
// minted tokenID and has not completed (pending or failed).
func GetVMRotatingToToken(engine db.Queryable, workerID, tokenID int) (*structs.VM, error) {
	return getVM(engine, "worker_id = ? AND rotated_token_id = ? AND token_rotation IN ('pending','failed') AND destroyed_at IS NULL ORDER BY id DESC LIMIT 1", workerID, tokenID)
}

func GetJoiningVMByWorker(engine db.Queryable, workerID int) (*structs.VM, error) {
	// Adopted VMs never join: their runner was running before Lattice knew
	// the VM, and its token is not a seed token.
	return getVM(engine, "worker_id = ? AND online_at IS NULL AND status IN ('pending','provisioning') AND origin = 'created' ORDER BY id DESC LIMIT 1", workerID)
}

// GetLiveVMByHVID is the live (not destroyed) VM on a server with this
// Hyper-V id.
func GetLiveVMByHVID(engine db.Queryable, serverID int, hvID string) (*structs.VM, error) {
	return getVM(engine, "server_id = ? AND hv_id = ? AND status <> 'destroyed' ORDER BY id DESC LIMIT 1", serverID, hvID)
}

// GetReleasedAdoptedVM is the newest destroyed adopted VM row for a
// server's Hyper-V id (released, or an adopt that failed): adopting the VM
// again revives it, so its MAC and lattice id stay one row's.
func GetReleasedAdoptedVM(engine db.Queryable, serverID int, hvID string) (*structs.VM, error) {
	return getVM(engine, "server_id = ? AND hv_id = ? AND status = 'destroyed' AND origin = 'adopted' ORDER BY id DESC LIMIT 1", serverID, hvID)
}

// GetLiveVMByWorker is the live VM a worker runs on.
func GetLiveVMByWorker(engine db.Queryable, workerID int) (*structs.VM, error) {
	return getVM(engine, "worker_id = ? AND status <> 'destroyed' ORDER BY id DESC LIMIT 1", workerID)
}

// AdoptVMRequest is an adopted VM row: status pending (step adopting) until
// the host's vm_adopt answers.
type AdoptVMRequest struct {
	ServerID        int
	HVID, Name, MAC string
	IP              *string
	WorkerID        *int
	VCPU            int
	RAMMB, DiskGB   int64
	JobID           string
	CreatedByUserID *int
	Reason          string
	At              time.Time
}

// InsertAdoptedVM adds an adopted VM (its own plan_id, image "adopted").
func InsertAdoptedVM(engine db.Queryable, r AdoptVMRequest, planID string) (int, error) {
	res, err := engine.Exec(`INSERT INTO vms (server_id, worker_id, name, image, vcpu, ram_mb, disk_gb, mac, ip, hv_id,
		status, step, job_id, created_by_user_id, reason, plan_id, provisioning_at, origin)
		VALUES (?,?,?,'adopted',?,?,?,?,?,?,'pending','adopting',?,?,?,?,?,'adopted')`,
		r.ServerID, r.WorkerID, r.Name, r.VCPU, r.RAMMB, r.DiskGB, r.MAC, r.IP, r.HVID, r.JobID, r.CreatedByUserID,
		truncate(r.Reason, 512), planID, r.At)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	return int(id), err
}

// ReviveAdoptedVM turns a destroyed adopted row back into an adopt in
// progress (same id, so the same lattice-vm:<id> marker).
func ReviveAdoptedVM(engine db.Queryable, id int, r AdoptVMRequest) error {
	_, err := engine.Exec(`UPDATE vms SET worker_id = ?, name = ?, vcpu = ?, ram_mb = ?, disk_gb = ?, mac = ?, ip = ?,
		status = 'pending', step = 'adopting', job_id = ?, error = NULL, drift = NULL, pending_spec = NULL,
		created_by_user_id = ?, reason = ?, provisioning_at = ?, online_at = NULL, destroyed_at = NULL,
		destroy_reason = NULL WHERE id = ? AND origin = 'adopted' AND status = 'destroyed'`,
		r.WorkerID, r.Name, r.VCPU, r.RAMMB, r.DiskGB, r.MAC, r.IP, r.JobID, r.CreatedByUserID, truncate(r.Reason, 512), r.At, id)
	return err
}

// StuckAdoptions are adopts still waiting for the host since before cutoff.
func StuckAdoptions(engine db.Queryable, cutoff time.Time) ([]structs.VM, error) {
	rows, err := engine.Query("SELECT "+vmColumns+" FROM vms WHERE origin = 'adopted' AND status = 'pending' AND provisioning_at < ?", cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []structs.VM{}
	for rows.Next() {
		v, err := scanVM(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *v)
	}
	return out, rows.Err()
}

// ListVMsFilter narrows ListVMs. Destroyed VMs are left out unless asked.
type ListVMsFilter struct {
	ServerID         *int
	Statuses         []string
	IncludeDestroyed bool
}

func ListVMs(engine db.Queryable, f ListVMsFilter) ([]structs.VM, error) {
	where := []string{"1=1"}
	var args []any
	if f.ServerID != nil {
		where = append(where, "server_id = ?")
		args = append(args, *f.ServerID)
	}
	if len(f.Statuses) > 0 {
		where = append(where, "status IN (?"+strings.Repeat(",?", len(f.Statuses)-1)+")")
		for _, s := range f.Statuses {
			args = append(args, s)
		}
	} else if !f.IncludeDestroyed {
		where = append(where, "status <> 'destroyed'")
	}
	rows, err := engine.Query("SELECT "+vmColumns+" FROM vms WHERE "+strings.Join(where, " AND ")+" ORDER BY id DESC", args...)
	if err != nil {
		return nil, fmt.Errorf("failed to list vms: %w", err)
	}
	defer rows.Close()
	out := []structs.VM{}
	for rows.Next() {
		v, err := scanVM(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *v)
	}
	return out, rows.Err()
}

// InsertVMRequest is a new VM row (status pending). The name and worker are
// set by SetVMIdentity once the id is known.
type InsertVMRequest struct {
	ServerID                          int
	Image, MAC, PlanID                string
	VCPU                              int
	RAMMB, DiskGB                     int64
	CreatedByUserID, CreatedByTokenID *int
	AgentSession, Reason, Ref         *string
}

func InsertVM(engine db.Queryable, r InsertVMRequest) (int, error) {
	res, err := engine.Exec(`INSERT INTO vms (server_id, name, image, vcpu, ram_mb, disk_gb, mac,
		status, created_by_user_id, created_by_token_id, agent_session, reason, ref, plan_id)
		VALUES (?,?,?,?,?,?,?,'pending',?,?,?,?,?,?)`,
		r.ServerID, "pending-"+r.PlanID[:8], r.Image, r.VCPU, r.RAMMB, r.DiskGB, r.MAC,
		r.CreatedByUserID, r.CreatedByTokenID, r.AgentSession, r.Reason, r.Ref, r.PlanID)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	return int(id), err
}

// SetVMIdentity sets the name and the worker record the VM becomes.
func SetVMIdentity(engine db.Queryable, id int, name string, workerID int) error {
	_, err := engine.Exec("UPDATE vms SET name = ?, worker_id = ? WHERE id = ?", name, workerID, id)
	return err
}

// VMNameTaken reports whether a live VM or an active worker uses name.
func VMNameTaken(engine db.Queryable, name string) (bool, error) {
	var n int
	err := engine.QueryRow(`SELECT (SELECT COUNT(*) FROM vms WHERE name = ? AND status <> 'destroyed')
		+ (SELECT COUNT(*) FROM workers WHERE name = ? AND active = 1)`, name, name).Scan(&n)
	return n > 0, err
}

// VMUpdate sets the non-nil fields. ClearX fields set the column to NULL.
type VMUpdate struct {
	Status, Step, JobID, Error, Drift, ConsoleTail, HVID, IP, UnifiReservation *string
	WorkerTokenID                                                              *int
	Attempt                                                                    *int
	VCPU                                                                       *int
	RAMMB, DiskGB                                                              *int64
	PendingSpec                                                                json.RawMessage
	ClearError, ClearDrift, ClearPendingSpec, ClearUnifi                       bool
	ProvisioningAt, OnlineAt, DestroyedAt, FailedAt                            *time.Time
	// Seed-token rotation. ClearTokenRotation resets all three (a new seed).
	TokenRotation      *string
	TokenRotatedAt     *time.Time
	RotatedTokenID     *int
	ClearTokenRotation bool
}

func UpdateVM(engine db.Queryable, id int, u VMUpdate) error {
	var sets []string
	var args []any
	add := func(col string, v any) { sets = append(sets, col+" = ?"); args = append(args, v) }
	if u.Status != nil {
		add("status", *u.Status)
	}
	if u.Step != nil {
		add("step", *u.Step)
	}
	if u.JobID != nil {
		add("job_id", *u.JobID)
	}
	if u.Error != nil {
		add("error", truncate(*u.Error, 1024))
	}
	if u.ClearError {
		sets = append(sets, "error = NULL")
	}
	if u.Drift != nil {
		add("drift", truncate(*u.Drift, 255))
	}
	if u.ClearDrift {
		sets = append(sets, "drift = NULL")
	}
	if u.ConsoleTail != nil {
		add("console_tail", *u.ConsoleTail)
	}
	if u.HVID != nil {
		add("hv_id", *u.HVID)
	}
	if u.IP != nil {
		add("ip", *u.IP)
	}
	if u.UnifiReservation != nil {
		add("unifi_reservation", *u.UnifiReservation)
	}
	if u.ClearUnifi {
		sets = append(sets, "unifi_reservation = NULL")
	}
	if u.WorkerTokenID != nil {
		add("worker_token_id", *u.WorkerTokenID)
	}
	if u.Attempt != nil {
		add("attempt", *u.Attempt)
	}
	if u.VCPU != nil {
		add("vcpu", *u.VCPU)
	}
	if u.RAMMB != nil {
		add("ram_mb", *u.RAMMB)
	}
	if u.DiskGB != nil {
		add("disk_gb", *u.DiskGB)
	}
	if u.PendingSpec != nil {
		add("pending_spec", string(u.PendingSpec))
	}
	if u.ClearPendingSpec {
		sets = append(sets, "pending_spec = NULL")
	}
	if u.ProvisioningAt != nil {
		add("provisioning_at", *u.ProvisioningAt)
	}
	if u.OnlineAt != nil {
		add("online_at", *u.OnlineAt)
	}
	if u.DestroyedAt != nil {
		add("destroyed_at", *u.DestroyedAt)
	}
	if u.FailedAt != nil {
		add("failed_at", *u.FailedAt)
	}
	if u.ClearTokenRotation {
		sets = append(sets, "token_rotation = NULL", "token_rotated_at = NULL", "rotated_token_id = NULL")
	}
	if u.TokenRotation != nil {
		add("token_rotation", *u.TokenRotation)
	}
	if u.TokenRotatedAt != nil {
		add("token_rotated_at", *u.TokenRotatedAt)
	}
	if u.RotatedTokenID != nil {
		add("rotated_token_id", *u.RotatedTokenID)
	}
	if len(sets) == 0 {
		return nil
	}
	args = append(args, id)
	_, err := engine.Exec("UPDATE vms SET "+strings.Join(sets, ", ")+" WHERE id = ?", args...)
	return err
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// VMStep is one entry in vms.steps.
type VMStep struct {
	JobID  string    `json:"job_id"`
	Op     string    `json:"op"`
	Step   string    `json:"step,omitempty"`
	Status string    `json:"status"`
	Error  string    `json:"error,omitempty"`
	At     time.Time `json:"at"`
}

// maxVMSteps bounds vms.steps; older entries fall off.
const maxVMSteps = 100

// AppendVMStep adds a step entry (and keeps the last maxVMSteps).
func AppendVMStep(engine db.Queryable, id int, st VMStep) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	// JSON_ARRAY_APPEND on NULL yields NULL, so seed with [].
	if _, err := engine.Exec("UPDATE vms SET steps = JSON_ARRAY_APPEND(COALESCE(steps, JSON_ARRAY()), '$', JSON_EXTRACT(?, '$')) WHERE id = ?", string(b), id); err != nil {
		return err
	}
	_, err = engine.Exec("UPDATE vms SET steps = JSON_REMOVE(steps, '$[0]') WHERE id = ? AND JSON_LENGTH(steps) > ?", id, maxVMSteps)
	return err
}

// LockServer takes the server row lock that serialises VM allocation on it.
// Call inside a transaction.
func LockServer(tx db.Queryable, serverID int) error {
	var id int
	err := tx.QueryRow("SELECT id FROM servers WHERE id = ? AND active = 1 FOR UPDATE", serverID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// MACTaken reports whether a MAC is already used by a VM (any status but
// destroyed).
func MACTaken(engine db.Queryable, mac string) (bool, error) {
	var n int
	err := engine.QueryRow("SELECT COUNT(*) FROM vms WHERE mac = ?", mac).Scan(&n)
	return n > 0, err
}

// MACTakenByOther reports whether any VM row but exceptID (0: none) holds
// the MAC (uq_vms_mac covers destroyed rows too).
func MACTakenByOther(engine db.Queryable, mac string, exceptID int) (bool, error) {
	var n int
	err := engine.QueryRow("SELECT COUNT(*) FROM vms WHERE mac = ? AND id <> ?", mac, exceptID).Scan(&n)
	return n > 0, err
}

// ---- plans ----

func InsertVMPlan(engine db.Queryable, p structs.VMPlan) error {
	_, err := engine.Exec(`INSERT INTO vm_plans (plan_id, spec_hash, spec, server_id, fit, created_by_user_id, created_by_token_id, expires_at)
		VALUES (?,?,?,?,?,?,?,?)`, p.PlanID, p.SpecHash, string(p.Spec), p.ServerID, p.Fit, p.CreatedByUserID, p.CreatedByTokenID, p.ExpiresAt)
	return err
}

func GetVMPlan(engine db.Queryable, planID string) (*structs.VMPlan, error) {
	var p structs.VMPlan
	var spec []byte
	err := engine.QueryRow(`SELECT plan_id, spec_hash, spec, server_id, fit, created_by_user_id, created_by_token_id, expires_at, created_at
		FROM vm_plans WHERE plan_id = ?`, planID).Scan(&p.PlanID, &p.SpecHash, &spec, &p.ServerID, &p.Fit,
		&p.CreatedByUserID, &p.CreatedByTokenID, &p.ExpiresAt, &p.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	p.Spec = rawJSON(spec)
	return &p, nil
}

// PurgeVMPlans deletes plans that expired before cutoff and never became a
// VM (a VM keeps its plan for idempotency and the audit trail).
func PurgeVMPlans(engine db.Queryable, cutoff time.Time) (int64, error) {
	res, err := engine.Exec("DELETE FROM vm_plans WHERE expires_at < ? AND plan_id NOT IN (SELECT plan_id FROM vms)", cutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ---- worker side ----

// SetWorkerServer binds a worker to the server its VM runs on.
func SetWorkerServer(engine db.Queryable, workerID, serverID int) error {
	_, err := engine.Exec("UPDATE workers SET server_id = ? WHERE id = ?", serverID, workerID)
	return err
}

// ClearWorkerServer unbinds a worker from its server (a released VM).
func ClearWorkerServer(engine db.Queryable, workerID int) error {
	_, err := engine.Exec("UPDATE workers SET server_id = NULL WHERE id = ?", workerID)
	return err
}

// DeactivateWorkerTokens revokes every token of a worker.
func DeactivateWorkerTokens(engine db.Queryable, workerID int) error {
	_, err := engine.Exec("UPDATE worker_tokens SET active = 0 WHERE worker_id = ?", workerID)
	return err
}

// ActiveStacksOnWorker lists the names of active stacks placed on a worker.
func ActiveStacksOnWorker(engine db.Queryable, workerID int) ([]string, error) {
	rows, err := engine.Query("SELECT name FROM stacks WHERE worker_id = ? AND active = 1 ORDER BY name", workerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}
