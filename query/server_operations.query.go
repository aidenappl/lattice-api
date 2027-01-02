package query

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/aidenappl/lattice-api/db"
)

// Server patch / rearm operations (APL-931).

// ServerOperation is one plan and the run it becomes.
type ServerOperation struct {
	ID              int             `json:"id"`
	PlanID          string          `json:"plan_id"`
	Kind            string          `json:"kind"`
	ServerID        int             `json:"server_id"`
	RollingID       *string         `json:"rolling_id"`
	RollingIndex    *int            `json:"rolling_index"`
	Status          string          `json:"status"`
	Step            *string         `json:"step"`
	Steps           json.RawMessage `json:"steps"`
	Plan            json.RawMessage `json:"plan"`
	Report          json.RawMessage `json:"report"`
	Error           *string         `json:"error"`
	JobID           *string         `json:"job_id"`
	AckUnmanagedVMs bool            `json:"ack_unmanaged_vms"`
	// MoveStateless: the run moves stateless stacks off the server's
	// workers before maintenance (migration 036).
	MoveStateless bool `json:"move_stateless"`
	// AcceptStatefulDowntime: the plan was made with
	// accept_stateful_downtime (migration 041, APL-1388). Set when planned;
	// a run must pass the same value.
	AcceptStatefulDowntime bool       `json:"accept_stateful_downtime"`
	CreatedByUserID        *int       `json:"created_by_user_id"`
	ExpiresAt              time.Time  `json:"expires_at"`
	StartedAt              *time.Time `json:"started_at"`
	FinishedAt             *time.Time `json:"finished_at"`
	UpdatedAt              time.Time  `json:"updated_at"`
	CreatedAt              time.Time  `json:"created_at"`
}

const opColumns = `id, plan_id, kind, server_id, rolling_id, rolling_index, status, step, steps, plan, report, error, job_id,
	ack_unmanaged_vms, move_stateless, accept_stateful_downtime, created_by_user_id, expires_at, started_at, finished_at, updated_at, created_at`

func scanOp(row scanner) (*ServerOperation, error) {
	var o ServerOperation
	var steps, plan, report []byte
	err := row.Scan(&o.ID, &o.PlanID, &o.Kind, &o.ServerID, &o.RollingID, &o.RollingIndex, &o.Status, &o.Step, &steps,
		&plan, &report, &o.Error, &o.JobID, &o.AckUnmanagedVMs, &o.MoveStateless, &o.AcceptStatefulDowntime, &o.CreatedByUserID, &o.ExpiresAt, &o.StartedAt,
		&o.FinishedAt, &o.UpdatedAt, &o.CreatedAt)
	if err != nil {
		return nil, err
	}
	o.Steps, o.Plan, o.Report = rawJSON(steps), rawJSON(plan), rawJSON(report)
	return &o, nil
}

func getOp(engine db.Queryable, where string, args ...any) (*ServerOperation, error) {
	o, err := scanOp(engine.QueryRow("SELECT "+opColumns+" FROM server_operations WHERE "+where, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return o, err
}

func GetServerOperation(engine db.Queryable, id int) (*ServerOperation, error) {
	return getOp(engine, "id = ?", id)
}

func GetServerOperationByPlan(engine db.Queryable, planID string) (*ServerOperation, error) {
	return getOp(engine, "plan_id = ?", planID)
}

// ListServerOperations lists operations, newest first; serverID 0 = all,
// statuses empty = all.
func ListServerOperations(engine db.Queryable, serverID int, statuses []string, limit int) ([]ServerOperation, error) {
	return ListServerOperationsFiltered(engine, serverID, statuses, nil, limit)
}

// ListServerOperationsFiltered is ListServerOperations limited to some kinds
// (none = every kind).
func ListServerOperationsFiltered(engine db.Queryable, serverID int, statuses, kinds []string, limit int) ([]ServerOperation, error) {
	where := []string{"1=1"}
	var args []any
	if len(kinds) > 0 {
		where = append(where, "kind IN "+idList(len(kinds)))
		for _, k := range kinds {
			args = append(args, k)
		}
	}
	if serverID > 0 {
		where = append(where, "server_id = ?")
		args = append(args, serverID)
	}
	if len(statuses) > 0 {
		where = append(where, "status IN (?"+strings.Repeat(",?", len(statuses)-1)+")")
		for _, s := range statuses {
			args = append(args, s)
		}
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	args = append(args, limit)
	rows, err := engine.Query("SELECT "+opColumns+" FROM server_operations WHERE "+strings.Join(where, " AND ")+" ORDER BY id DESC LIMIT ?", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ServerOperation{}
	for rows.Next() {
		o, err := scanOp(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *o)
	}
	return out, rows.Err()
}

// InsertServerOperation stores a plan (status planned).
func InsertServerOperation(engine db.Queryable, o ServerOperation) (int, error) {
	res, err := engine.Exec(`INSERT INTO server_operations (plan_id, kind, server_id, rolling_id, rolling_index, status, plan,
		accept_stateful_downtime, created_by_user_id, expires_at) VALUES (?,?,?,?,?,'planned',?,?,?,?)`,
		o.PlanID, o.Kind, o.ServerID, o.RollingID, o.RollingIndex, string(o.Plan), o.AcceptStatefulDowntime, o.CreatedByUserID, o.ExpiresAt)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	return int(id), err
}

// Operation kinds that take a server down (patch, rearm): one at a time
// across the fleet. Agent updates and image builds (APL-1024) only exclude
// other operations on the same server.
const fleetKinds = "'patch','rearm'"

func idList(n int) string { return "(?" + strings.Repeat(",?", n-1) + ")" }

// StartServerOperations starts a plan: the first operation runs, the rest (a
// rolling run's later servers) are queued. It refuses unless every one is
// still planned and unexpired and no patch or rearm is running or queued
// anywhere, nor any operation on one of these servers. Run it in a
// transaction: a partial update must roll back. ack and move are stored on
// every one (move: move_stateless).
func StartServerOperations(engine db.Queryable, ids, serverIDs []int, ack, move bool, now time.Time) (bool, error) {
	if len(ids) == 0 || len(serverIDs) == 0 {
		return false, nil
	}
	args := []any{}
	for _, id := range serverIDs {
		args = append(args, id)
	}
	args = append(args, ids[0], ids[0], now, ack, move)
	for _, id := range ids {
		args = append(args, id)
	}
	args = append(args, now)
	res, err := engine.Exec(`UPDATE server_operations o
		JOIN (SELECT COUNT(*) AS n FROM server_operations WHERE status IN ('running','queued')
			AND (kind IN (`+fleetKinds+`) OR server_id IN `+idList(len(serverIDs))+`)) r
		SET o.status = IF(o.id = ?, 'running', 'queued'), o.started_at = IF(o.id = ?, ?, o.started_at),
			o.ack_unmanaged_vms = ?, o.move_stateless = ?
		WHERE o.id IN `+idList(len(ids))+` AND o.status = 'planned' AND o.expires_at >= ? AND r.n = 0`, args...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return int(n) == len(ids), err
}

// PromoteQueuedOperation starts the next server of a rolling run, only
// while no patch or rearm runs anywhere and nothing runs on that server.
func PromoteQueuedOperation(engine db.Queryable, id, serverID int, now time.Time) (bool, error) {
	res, err := engine.Exec(`UPDATE server_operations o
		JOIN (SELECT COUNT(*) AS n FROM server_operations WHERE status = 'running'
			AND (kind IN (`+fleetKinds+`) OR server_id = ?)) r
		SET o.status = 'running', o.started_at = ?
		WHERE o.id = ? AND o.status = 'queued' AND r.n = 0`, serverID, now, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// InsertTrackedOperation records an agent update or image build (with its
// host job id) as running, only when no other operation is running or
// queued on that server. ok is false when one is.
func InsertTrackedOperation(engine db.Queryable, o ServerOperation, now time.Time) (int, bool, error) {
	res, err := engine.Exec(`INSERT INTO server_operations (plan_id, kind, server_id, status, plan, job_id,
		created_by_user_id, expires_at, started_at)
		SELECT ?, ?, ?, 'running', ?, ?, ?, ?, ? FROM DUAL
		WHERE NOT EXISTS (SELECT 1 FROM server_operations WHERE server_id = ? AND status IN ('running','queued'))`,
		o.PlanID, o.Kind, o.ServerID, string(o.Plan), o.JobID, o.CreatedByUserID, now, now, o.ServerID)
	if err != nil {
		return 0, false, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return 0, false, err
	}
	id, err := res.LastInsertId()
	return int(id), true, err
}

// GetServerOperationByJobID is the operation whose host job this is.
func GetServerOperationByJobID(engine db.Queryable, jobID string) (*ServerOperation, error) {
	return getOp(engine, "job_id = ? ORDER BY id DESC LIMIT 1", jobID)
}

// FinishTrackedOperation ends a running agent update or image build, only
// if it is still running (a late host report and the timeout sweep race).
// It reports whether it finished it.
func FinishTrackedOperation(engine db.Queryable, id int, status string, errMsg *string, report json.RawMessage, now time.Time) (bool, error) {
	var e any
	if errMsg != nil {
		e = truncate(*errMsg, 1024)
	}
	res, err := engine.Exec(`UPDATE server_operations SET status = ?, error = ?, report = ?, finished_at = ?
		WHERE id = ? AND status = 'running'`, status, e, jsonArg(report), now, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ListRunningOperationsOfKinds lists running operations of these kinds that
// started before the cutoff (tracked jobs the host never finished).
func ListRunningOperationsOfKinds(engine db.Queryable, kinds []string, startedBefore time.Time) ([]ServerOperation, error) {
	if len(kinds) == 0 {
		return nil, nil
	}
	args := []any{}
	for _, k := range kinds {
		args = append(args, k)
	}
	args = append(args, startedBefore)
	rows, err := engine.Query("SELECT "+opColumns+" FROM server_operations WHERE status = 'running' AND kind IN "+
		idList(len(kinds))+" AND started_at < ? ORDER BY id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ServerOperation{}
	for rows.Next() {
		o, err := scanOp(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *o)
	}
	return out, rows.Err()
}

// SetServerAgentOutdatedSince records (or with nil clears) when the server's
// agent was first seen behind the latest lattice-host release.
func SetServerAgentOutdatedSince(engine db.Queryable, serverID int, since *time.Time) error {
	_, err := engine.Exec("UPDATE servers SET agent_outdated_since = ? WHERE id = ?", since, serverID)
	return err
}

// SetServerMaintHelper records host_capacity's maint_helper and
// maint_helper_version (nil: not reported) (APL-931).
func SetServerMaintHelper(engine db.Queryable, serverID int, helper, version *string) error {
	_, err := engine.Exec("UPDATE servers SET maint_helper = ?, maint_helper_version = ? WHERE id = ?", helper, version, serverID)
	return err
}

// OpUpdate sets the non-nil fields.
type OpUpdate struct {
	Status, Step, Error, JobID *string
	Report                     json.RawMessage
	FinishedAt                 *time.Time
}

func UpdateServerOperation(engine db.Queryable, id int, u OpUpdate) error {
	var sets []string
	var args []any
	add := func(col string, v any) { sets = append(sets, col+" = ?"); args = append(args, v) }
	if u.Status != nil {
		add("status", *u.Status)
	}
	if u.Step != nil {
		add("step", *u.Step)
	}
	if u.Error != nil {
		add("error", truncate(*u.Error, 1024))
	}
	if u.JobID != nil {
		add("job_id", *u.JobID)
	}
	if u.Report != nil {
		add("report", string(u.Report))
	}
	if u.FinishedAt != nil {
		add("finished_at", *u.FinishedAt)
	}
	if len(sets) == 0 {
		return nil
	}
	args = append(args, id)
	_, err := engine.Exec("UPDATE server_operations SET "+strings.Join(sets, ", ")+" WHERE id = ?", args...)
	return err
}

// OpStep is one entry in server_operations.steps.
type OpStep struct {
	Step   string         `json:"step"`
	Status string         `json:"status"` // started, ok, failed, skipped
	Detail map[string]any `json:"detail,omitempty"`
	At     time.Time      `json:"at"`
}

func AppendServerOperationStep(engine db.Queryable, id int, st OpStep) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	_, err = engine.Exec("UPDATE server_operations SET steps = JSON_ARRAY_APPEND(COALESCE(steps, JSON_ARRAY()), '$', JSON_EXTRACT(?, '$')) WHERE id = ?", string(b), id)
	return err
}

// ActiveDatabasesOnWorker names the active managed database instances on a
// worker (they cannot move).
func ActiveDatabasesOnWorker(engine db.Queryable, workerID int) ([]string, error) {
	return names(engine, "SELECT name FROM database_instances WHERE worker_id = ? AND active = 1 ORDER BY name", workerID)
}

// WorkersOnServer lists active workers bound to a server (workers.server_id).
func WorkersOnServer(engine db.Queryable, serverID int) ([]int, error) {
	rows, err := engine.Query("SELECT id FROM workers WHERE server_id = ? AND active = 1 ORDER BY id", serverID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func names(engine db.Queryable, q string, args ...any) ([]string, error) {
	rows, err := engine.Query(q, args...)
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

// InterruptRunningOperations marks operations a restarted API was running
// as interrupted (maintenance is left on). Returns them.
// Only patch and rearm runs are driven by the API; agent updates and image
// builds run on the host and still report after an API restart.
func InterruptRunningOperations(engine db.Queryable, now time.Time) ([]ServerOperation, error) {
	all, err := ListServerOperations(engine, 0, []string{"running", "queued"}, 200)
	if err != nil {
		return nil, err
	}
	var ops []ServerOperation
	for _, o := range all {
		if o.Kind != "patch" && o.Kind != "rearm" {
			continue
		}
		ops = append(ops, o)
		if _, err := engine.Exec(`UPDATE server_operations SET status = 'interrupted', finished_at = ?,
			error = 'lattice-api restarted during the operation; maintenance is left on' WHERE id = ?`, now, o.ID); err != nil {
			return nil, err
		}
	}
	return ops, nil
}

// PlanWorkerRow is a worker as the patch planner sees it.
type PlanWorkerRow struct {
	ID       int
	Name     string
	ServerID *int
	Active   bool
	Labels   *string
}

// ListPlanWorkers lists every active worker with its server binding.
func ListPlanWorkers(engine db.Queryable) ([]PlanWorkerRow, error) {
	rows, err := engine.Query("SELECT id, name, server_id, active, labels FROM workers WHERE active = 1 ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PlanWorkerRow{}
	for rows.Next() {
		var w PlanWorkerRow
		if err := rows.Scan(&w.ID, &w.Name, &w.ServerID, &w.Active, &w.Labels); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// CancelQueuedOperations cancels a rolling run's queued servers.
func CancelQueuedOperations(engine db.Queryable, rollingID, reason string, now time.Time) error {
	_, err := engine.Exec(`UPDATE server_operations SET status = 'cancelled', error = ?, finished_at = ?
		WHERE rolling_id = ? AND status = 'queued'`, truncate(reason, 1024), now, rollingID)
	return err
}

// NextQueuedOperation is a rolling run's next queued server, by index.
func NextQueuedOperation(engine db.Queryable, rollingID string) (*ServerOperation, error) {
	return getOp(engine, "rolling_id = ? AND status = 'queued' ORDER BY rolling_index LIMIT 1", rollingID)
}

// ListRollingOperations lists a rolling run's operations in order.
func ListRollingOperations(engine db.Queryable, rollingID string) ([]ServerOperation, error) {
	rows, err := engine.Query("SELECT "+opColumns+" FROM server_operations WHERE rolling_id = ? ORDER BY rolling_index", rollingID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ServerOperation{}
	for rows.Next() {
		o, err := scanOp(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *o)
	}
	return out, rows.Err()
}

// SetVMDestroyReason records why a VM is being destroyed.
func SetVMDestroyReason(engine db.Queryable, id int, reason string) error {
	_, err := engine.Exec("UPDATE vms SET destroy_reason = ? WHERE id = ?", truncate(reason, 512), id)
	return err
}
