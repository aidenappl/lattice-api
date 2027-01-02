package routers

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/logger"
	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/socket"
	"github.com/aidenappl/lattice-api/structs"
)

// Server patch / licence rearm runs (APL-931). A run is a fixed step
// sequence (OpSteps); each step is logged in server_operations.steps, emitted
// as a server.patch.<step> Monitor event and the outcome goes to audit_log.
// Only one patch or rearm runs at a time across all servers, so a rolling
// run never takes two servers down together. Agent updates and image builds
// (server_tracked_ops.go) share the table and exclude any other operation
// on their own server only.

// Operation statuses.
const (
	OPS_PLANNED      = "planned"
	OPS_QUEUED       = "queued"
	OPS_RUNNING      = "running"
	OPS_SUCCEEDED    = "succeeded"
	OPS_FAILED       = "failed"
	OPS_BLOCKED      = "failed_blocked"
	OPS_UNREACHABLE  = "failed_host_unreachable"
	OPS_VMS_NOT_BACK = "failed_vms_not_back"
	OPS_VERIFY       = "failed_verification"
	OPS_CANCELLED    = "cancelled"
	OPS_INTERRUPTED  = "interrupted"
)

// Steps.
const (
	// STEP_MOVE_STACKS runs first, only with move_stateless: before
	// maintenance and any host change.
	STEP_MOVE_STACKS     = "move_stacks"
	STEP_MAINTENANCE_ON  = "maintenance_on"
	STEP_DRAIN_CHECK     = "drain_check"
	STEP_VM_SHUTDOWN     = "vm_shutdown"
	STEP_UPDATES_INSTALL = "updates_install"
	STEP_LICENCE_REARM   = "licence_rearm"
	STEP_HOST_REBOOT     = "host_reboot"
	STEP_HOST_RETURN     = "host_return"
	STEP_VM_START        = "vm_start"
	STEP_VERIFY          = "verify"
	STEP_MAINTENANCE_OFF = "maintenance_off"
)

// OpSteps is the step sequence of an operation kind.
func OpSteps(kind string) []string {
	work := STEP_UPDATES_INSTALL
	if kind == OP_REARM {
		work = STEP_LICENCE_REARM
	}
	return []string{STEP_MAINTENANCE_ON, STEP_DRAIN_CHECK, STEP_VM_SHUTDOWN, work, STEP_HOST_REBOOT,
		STEP_HOST_RETURN, STEP_VM_START, STEP_VERIFY, STEP_MAINTENANCE_OFF}
}

// PlanExpired is the 409 for running a plan that expired or was already
// used (data {code: "plan_expired", reason: "expired" | "used", plan_id,
// operation_id, server_id, status, expires_at}), or nil while it can run.
func PlanExpired(o query.ServerOperation, now time.Time) *VMError {
	reason, msg := "", ""
	switch {
	case o.Status != OPS_PLANNED:
		reason, msg = "used", "the plan was already used ("+o.Status+"): plan again"
	case now.After(o.ExpiresAt):
		reason, msg = "expired", "the plan expired: plan again"
	default:
		return nil
	}
	return &VMError{Status: 409, Code: ErrCodeServerPlanExpired, Message: msg, Data: map[string]any{
		"code": "plan_expired", "reason": reason, "plan_id": o.PlanID, "operation_id": o.ID,
		"server_id": o.ServerID, "status": o.Status, "expires_at": o.ExpiresAt}}
}

// ErrCodeServerPlanMismatch: a run's accept_stateful_downtime differs from
// the plan's (APL-1388; data.code "plan_mismatch"): plan again.
const ErrCodeServerPlanMismatch = 4116

// PlanMismatch is the 409 for running a plan with a different
// accept_stateful_downtime than it was made with, or nil when they match.
// The flag is part of the plan: a run can't add or drop it.
func PlanMismatch(o query.ServerOperation, accept bool) *VMError {
	if o.AcceptStatefulDowntime == accept {
		return nil
	}
	msg := "the plan was made without accept_stateful_downtime: plan again with it"
	if o.AcceptStatefulDowntime {
		msg = "the plan was made with accept_stateful_downtime: run it with the flag, or plan again without it"
	}
	return &VMError{Status: 409, Code: ErrCodeServerPlanMismatch, Message: msg, Data: map[string]any{
		"code": "plan_mismatch", "field": "accept_stateful_downtime", "planned": o.AcceptStatefulDowntime, "requested": accept,
		"plan_id": o.PlanID, "operation_id": o.ID, "server_id": o.ServerID}}
}

// RunSteps is a run's step sequence: OpSteps, after move_stacks when the
// run moves stateless stacks.
func RunSteps(kind string, moveStateless bool) []string {
	if !moveStateless {
		return OpSteps(kind)
	}
	return append([]string{STEP_MOVE_STACKS}, OpSteps(kind)...)
}

// OpOutcome is how a failed step ends the run.
type OpOutcome struct {
	Status string
	// MaintenanceOff: the server is back to normal and can leave
	// maintenance. Otherwise maintenance is left on for a person.
	MaintenanceOff bool
	// RestartVMs: the host never went down, so the VMs the run stopped are
	// started again.
	RestartVMs bool
	Priority   string
}

// FailureOutcome classifies a failed step. Before VMs go down a refusal
// simply undoes maintenance; once the host is unreachable or VMs do not come
// back, maintenance stays on and the event is P1.
func FailureOutcome(step string) OpOutcome {
	switch step {
	case STEP_MOVE_STACKS:
		// Nothing on the host was touched and maintenance is not on yet; the
		// stacks already moved stay moved (P2: a person checks them).
		return OpOutcome{Status: OPS_BLOCKED, Priority: "P2"}
	case STEP_MAINTENANCE_ON:
		return OpOutcome{Status: OPS_FAILED, Priority: "P3"}
	case STEP_DRAIN_CHECK:
		return OpOutcome{Status: OPS_BLOCKED, MaintenanceOff: true, Priority: "P3"}
	case STEP_VM_SHUTDOWN, STEP_UPDATES_INSTALL, STEP_LICENCE_REARM, STEP_HOST_REBOOT:
		return OpOutcome{Status: OPS_FAILED, RestartVMs: true, Priority: "P2"}
	case STEP_HOST_RETURN:
		return OpOutcome{Status: OPS_UNREACHABLE, Priority: "P1"}
	case STEP_VM_START:
		return OpOutcome{Status: OPS_VMS_NOT_BACK, Priority: "P1"}
	case STEP_VERIFY:
		return OpOutcome{Status: OPS_VERIFY, MaintenanceOff: true, Priority: "P2"}
	}
	return OpOutcome{Status: OPS_FAILED, Priority: "P2"}
}

// errSkipReboot ends the install step without a reboot (nothing installed).
var errSkipReboot = errors.New("nothing to install")

// ServerOps plans and runs operations.
type ServerOps struct {
	HostHub   *socket.HostHub
	WorkerHub *socket.WorkerHub
	VMs       *VMService
	Now       func() time.Time
	// Deploy is the deploy path a move_stateless run moves stacks with.
	Deploy *DeployHandler
	// Mover overrides the live stack mover (tests).
	Mover StackMover
	// plan overrides PlanFor (tests).
	plan func(kind string, srv *structs.Server, o PlanOptions) (ServerOpPlan, error)
	// hostSend and hostConnected override the host hub (tests).
	hostSend      func(serverID int, v any) error
	hostConnected func(serverID int) bool

	// Timeouts (zero = defaults).
	PlanTTL           time.Duration
	VMStopTimeout     time.Duration
	InstallTimeout    time.Duration
	RearmTimeout      time.Duration
	RebootDownTimeout time.Duration
	HostReturnTimeout time.Duration
	VMReturnTimeout   time.Duration
	VerifyTimeout     time.Duration
	MoveTimeout       time.Duration // per stack: deploy on the target (10 min)
	Poll              time.Duration

	mu   sync.Mutex
	jobs map[string]chan socket.HostJobStatus
}

func (s *ServerOps) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *ServerOps) sendHost(serverID int, v any) error {
	if s.hostSend != nil {
		return s.hostSend(serverID, v)
	}
	return s.HostHub.SendJSONToHost(serverID, v)
}

func (s *ServerOps) hostUp(serverID int) bool {
	if s.hostConnected != nil {
		return s.hostConnected(serverID)
	}
	return s.HostHub != nil && s.HostHub.IsConnected(serverID)
}

func (s *ServerOps) mover() StackMover {
	if s.Mover != nil {
		return s.Mover
	}
	return liveMover{deploy: s.Deploy, hub: s.WorkerHub}
}

func dur(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

// ---- planning ----

func labelsMap(raw *string) map[string]string { return parseWorkerLabels(raw) }

// planInput gathers what BuildServerOpPlan reads for one server.
func (s *ServerOps) planInput(kind string, srv *structs.Server, o PlanOptions) (ServerOpPlanInput, error) {
	in := ServerOpPlanInput{Kind: kind, Server: *srv, Connected: s.hostUp(srv.ID),
		Stacks: map[int][]structs.Stack{}, Databases: map[int][]string{}, MoveBlockers: map[int][]string{},
		RecordEphemeral: map[int][]string{}, StackMemoryMB: map[int]float64{}}
	o.Apply(&in)
	updates, err := query.ListServerUpdates(db.DB, srv.ID)
	if err != nil {
		return in, err
	}
	for _, u := range updates {
		if u.State == structs.UPDATE_STATE_PENDING {
			in.Pending = append(in.Pending, u)
		}
	}
	if st, err := query.GetServerUpdateStatus(db.DB, srv.ID); err == nil {
		var l socket.HostLicence
		if len(st.Licence) > 0 && json.Unmarshal(st.Licence, &l) == nil && l.Name != "" {
			in.Licence = &l
		}
	} else if !errors.Is(err, query.ErrNotFound) {
		return in, err
	}
	if in.Observed, err = query.ListServerVMs(db.DB, srv.ID); err != nil {
		return in, err
	}
	sid := srv.ID
	if in.LatticeVMs, err = query.ListVMs(db.DB, query.ListVMsFilter{ServerID: &sid}); err != nil {
		return in, err
	}
	rows, err := query.ListPlanWorkers(db.DB)
	if err != nil {
		return in, err
	}
	free := map[int]*float64{}
	if metrics, err := query.GetLatestMetricsForAllWorkers(db.DB); err == nil {
		for _, m := range metrics {
			free[m.WorkerID] = m.MemoryFreeMB
		}
	} else {
		// Without metrics no target's room can be checked: a move_stateless
		// plan blocks its movable stacks (APL-1389).
		logger.Warn("server", "plan: worker metrics unavailable", logger.F{"error": err})
	}
	for _, w := range rows {
		in.Workers = append(in.Workers, PlanInputWorker{ID: w.ID, Name: w.Name, ServerID: w.ServerID, Active: w.Active,
			Connected: s.WorkerHub != nil && s.WorkerHub.IsConnected(w.ID), Labels: labelsMap(w.Labels), FreeMemoryMB: free[w.ID]})
		if w.ServerID != nil && *w.ServerID == srv.ID {
			in.BoundWorkers = append(in.BoundWorkers, w.ID)
		}
	}
	affected := append([]int{}, in.BoundWorkers...)
	for _, v := range in.LatticeVMs {
		if v.WorkerID != nil {
			affected = append(affected, *v.WorkerID)
		}
	}
	active := true
	usage := recentContainerMemory(affected)
	for _, wid := range affected {
		id := wid
		stacks, err := query.ListStacks(db.DB, query.ListStacksRequest{WorkerID: &id, Active: &active, Limit: 500})
		if err != nil {
			return in, err
		}
		if stacks != nil {
			in.Stacks[id] = *stacks
			for _, st := range *stacks {
				containers, err := query.ListContainersByStack(db.DB, st.ID)
				if err != nil {
					return in, err
				}
				var cs []structs.Container
				if containers != nil {
					cs = *containers
				}
				reasons, ephemeral, err := stackRecordMoveBlockers(st, cs)
				if err != nil {
					return in, err
				}
				in.MoveBlockers[st.ID] = reasons
				in.RecordEphemeral[st.ID] = ephemeral
				if mb, ok := stackMemoryUse(cs, usage[id]); ok {
					in.StackMemoryMB[st.ID] = mb
				}
			}
		}
		if in.Databases[id], err = query.ActiveDatabasesOnWorker(db.DB, id); err != nil {
			return in, err
		}
	}
	return in, nil
}

// containerUsage is a worker's recent peak container memory, by container
// id and by name.
type containerUsage struct {
	byID   map[int]float64
	byName map[string]float64
}

// recentContainerMemory reads the affected workers' peak container memory
// over the last RecentContainerMemoryMinutes, in one bounded query
// (APL-1389). An error reads as none: the estimates fall back.
func recentContainerMemory(workerIDs []int) map[int]containerUsage {
	rows, err := query.ListRecentContainerMemory(db.DB, workerIDs, query.RecentContainerMemoryMinutes)
	if err != nil {
		logger.Warn("server", "plan: container metrics unavailable", logger.F{"worker_ids": workerIDs, "error": err})
		return map[int]containerUsage{}
	}
	return containerUsageByWorker(rows)
}

// containerUsageByWorker indexes recent container memory by worker, then
// container id and name; a key seen twice (a container recreated under a
// new id, or a rolling deploy's "-lattice-updating" copy under the same id)
// keeps the larger value.
func containerUsageByWorker(rows []query.ContainerMemory) map[int]containerUsage {
	out := map[int]containerUsage{}
	for _, m := range rows {
		u, ok := out[m.WorkerID]
		if !ok {
			u = containerUsage{byID: map[int]float64{}, byName: map[string]float64{}}
			out[m.WorkerID] = u
		}
		if m.ContainerID != nil && m.MaxMemUsageMB > u.byID[*m.ContainerID] {
			u.byID[*m.ContainerID] = m.MaxMemUsageMB
		}
		if m.MaxMemUsageMB > u.byName[m.ContainerName] {
			u.byName[m.ContainerName] = m.MaxMemUsageMB
		}
	}
	return out
}

// stackMemoryUse sums a stack's containers' recent memory use; false when
// none has a sample.
func stackMemoryUse(containers []structs.Container, u containerUsage) (float64, bool) {
	total, found := 0.0, false
	for _, c := range containers {
		mb, ok := u.byID[c.ID]
		if !ok {
			mb, ok = u.byName[c.Name]
		}
		if ok {
			total += mb
			found = true
		}
	}
	return total, found
}

// stackRecordMoveBlockers is why a stack's records (not its compose) keep
// it from moving: container volume mounts, stack volumes, an operator stop.
// Mounts and stack volume rows that are ephemeral under the stack's compose
// (APL-1376) don't block; their names come back as ephemeral.
func stackRecordMoveBlockers(st structs.Stack, containers []structs.Container) (out, ephemeral []string, err error) {
	vols := ClassifyStackVolumes(st.ComposeYAML)
	for _, c := range containers {
		if c.Volumes != nil {
			out = append(out, vols.RecordMountBlockers(c.Name, *c.Volumes)...)
		}
	}
	rows, err := query.ListVolumesByStack(db.DB, st.ID)
	if err != nil {
		return nil, nil, err
	}
	if rows != nil {
		for _, v := range *rows {
			if !vols.StackVolumeRowEphemeral(v.Name, v.MountPath) {
				out = append(out, "stack volumes")
				break
			}
		}
	}
	// An error reads as not stopped (the column may be missing).
	if stopped, err := query.IsStackStopped(db.DB, st.ID); err == nil && stopped {
		out = append(out, "stopped on purpose: moving it would start it")
	}
	return out, vols.Ephemeral, nil
}

// PlanFor builds a fresh plan for a server.
func (s *ServerOps) PlanFor(kind string, srv *structs.Server, o PlanOptions) (ServerOpPlan, error) {
	if s.plan != nil {
		return s.plan(kind, srv, o)
	}
	in, err := s.planInput(kind, srv, o)
	if err != nil {
		return ServerOpPlan{}, err
	}
	return BuildServerOpPlan(in), nil
}

// PlanSequence plans servers in order, each with the others as its rolling
// set and the memory the earlier ones' moves reserve on their targets
// (APL-1389). pins, when given, are each server's stored assignments.
func (s *ServerOps) PlanSequence(kind string, servers []*structs.Server, move, accept bool, pins []map[int]int) ([]ServerOpPlan, error) {
	ids := map[int]bool{}
	for _, srv := range servers {
		ids[srv.ID] = true
	}
	reserved := map[int]float64{}
	plans := make([]ServerOpPlan, 0, len(servers))
	for i, srv := range servers {
		others := map[int]bool{}
		for id := range ids {
			if id != srv.ID {
				others[id] = true
			}
		}
		o := PlanOptions{Rolling: others, MoveStateless: move, AcceptStatefulDowntime: accept, Reserved: map[int]float64{}}
		for w, mb := range reserved {
			o.Reserved[w] = mb
		}
		if i < len(pins) {
			o.Pinned = pins[i]
		}
		p, err := s.PlanFor(kind, srv, o)
		if err != nil {
			return nil, err
		}
		for _, t := range p.MoveTargets {
			reserved[t.WorkerID] += t.AssignedMB
		}
		plans = append(plans, p)
	}
	return plans, nil
}

// CreatePlans stores a plan per server (a rolling run when more than one).
// accept (accept_stateful_downtime) is stored on each: a run must match it.
func (s *ServerOps) CreatePlans(kind string, servers []*structs.Server, userID *int, move, accept bool) ([]query.ServerOperation, []ServerOpPlan, error) {
	var rollingID *string
	if len(servers) > 1 {
		r := newUUID()
		rollingID = &r
	}
	plans, err := s.PlanSequence(kind, servers, move, accept, nil)
	if err != nil {
		return nil, nil, err
	}
	var ops []query.ServerOperation
	for i, srv := range servers {
		b, err := json.Marshal(plans[i])
		if err != nil {
			return nil, nil, err
		}
		o := query.ServerOperation{PlanID: newUUID(), Kind: kind, ServerID: srv.ID, RollingID: rollingID, Plan: b,
			AcceptStatefulDowntime: accept, CreatedByUserID: userID, ExpiresAt: s.now().Add(dur(s.PlanTTL, 15*time.Minute))}
		if rollingID != nil {
			idx := i
			o.RollingIndex = &idx
		}
		id, err := query.InsertServerOperation(db.DB, o)
		if err != nil {
			return nil, nil, err
		}
		o.ID, o.Status = id, OPS_PLANNED
		ops = append(ops, o)
	}
	return ops, plans, nil
}

// rollingOthers is the other servers of an operation's rolling run.
func rollingOthers(op *query.ServerOperation) (map[int]bool, error) {
	others := map[int]bool{}
	if op.RollingID == nil {
		return others, nil
	}
	rolling, err := query.ListRollingOperations(db.DB, *op.RollingID)
	if err != nil {
		return nil, err
	}
	for _, o := range rolling {
		if o.ServerID != op.ServerID {
			others[o.ServerID] = true
		}
	}
	return others, nil
}

// RunRefusal says why a fresh plan cannot run now ("" = it can).
func RunRefusal(p ServerOpPlan, ack bool) string {
	if !p.Ready {
		return "the plan has blockers: " + strings.Join(p.Blockers, "; ")
	}
	if p.RequiresAck && !ack {
		return "running VMs that Lattice does not manage go down with the host: set ack_unmanaged_vms"
	}
	return ""
}

// ---- jobs ----

func newOpJobID(opID int, step string) string {
	b := make([]byte, 4)
	_, _ = rand.Read(b) // crypto/rand never fails on supported platforms
	return fmt.Sprintf("srvop-%d-%s-%s", opID, step, hex.EncodeToString(b))
}

// OnJobStatus delivers a terminal host_job_status for an operation job. It
// reports false for other jobs.
func (s *ServerOps) OnJobStatus(j socket.HostJobStatus) bool {
	if !strings.HasPrefix(j.JobID, "srvop-") {
		return false
	}
	if j.Status != "succeeded" && j.Status != "failed" {
		return true
	}
	s.mu.Lock()
	ch := s.jobs[j.JobID]
	delete(s.jobs, j.JobID)
	s.mu.Unlock()
	if ch != nil {
		ch <- j
	}
	return true
}

// job sends a maintenance command and waits for its result.
func (s *ServerOps) job(ctx context.Context, serverID int, msgType string, payload any, jobID string, timeout time.Duration) (socket.HostJobStatus, error) {
	ch := make(chan socket.HostJobStatus, 1)
	s.mu.Lock()
	if s.jobs == nil {
		s.jobs = map[string]chan socket.HostJobStatus{}
	}
	s.jobs[jobID] = ch
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.jobs, jobID)
		s.mu.Unlock()
	}()
	b, err := json.Marshal(payload)
	if err != nil {
		return socket.HostJobStatus{}, err
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return socket.HostJobStatus{}, err
	}
	if err := s.sendHost(serverID, socket.NewCommand(ctx, msgType, m)); err != nil {
		return socket.HostJobStatus{}, err
	}
	select {
	case j := <-ch:
		return j, nil
	case <-time.After(timeout):
		return socket.HostJobStatus{}, fmt.Errorf("%s did not finish within %s", msgType, timeout)
	case <-ctx.Done():
		return socket.HostJobStatus{}, ctx.Err()
	}
}

// waitFor polls cond until it is true or the timeout passes.
func (s *ServerOps) waitFor(ctx context.Context, timeout time.Duration, cond func() (bool, error)) error {
	deadline := time.Now().Add(timeout)
	poll := dur(s.Poll, 5*time.Second)
	for {
		ok, err := cond()
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		if time.Now().After(deadline) {
			return errTimeout
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}

var errTimeout = errors.New("timed out")

// ---- run ----

// opRun is one operation's run state.
type opRun struct {
	op      *query.ServerOperation
	plan    ServerOpPlan
	server  *structs.Server
	stopped []int // VMs this run stopped
	report  map[string]any
	licence *socket.HostLicence
	since   time.Time
	noBoot  bool
	// accepted is the stored plan: its move assignments are pinned and its
	// downtime is all an accept_stateful_downtime run may take down.
	accepted ServerOpPlan
}

func (s *ServerOps) record(ctx context.Context, r *opRun, step, status string, detail map[string]any) {
	if err := query.AppendServerOperationStep(db.DB, r.op.ID, query.OpStep{Step: step, Status: status, Detail: detail, At: s.now()}); err != nil {
		logger.WarnCtx(ctx, "server", "could not record operation step", logger.F{"operation_id": r.op.ID, "error": err})
	}
	if status == "started" {
		if err := query.UpdateServerOperation(db.DB, r.op.ID, query.OpUpdate{Step: &step}); err != nil {
			logger.WarnCtx(ctx, "server", "could not record operation step", logger.F{"operation_id": r.op.ID, "error": err})
		}
	}
	level := logger.LevelInfo
	if status == "failed" {
		level = logger.LevelWarn
	}
	f := logger.F{"operation_id": r.op.ID, "plan_id": r.op.PlanID, "kind": r.op.Kind, "server_id": r.op.ServerID,
		"step": step, "status": status}
	for k, v := range detail {
		f[k] = v
	}
	logger.EventCtx(ctx, level, "server.patch."+step, "server", "server operation step "+status, f)
}

// Start claims a fresh plan and runs it (and, for a rolling run, queues the
// rest). Callers have re-planned and checked RunRefusal.
func (s *ServerOps) Start(ctx context.Context, ops []query.ServerOperation, ack, move bool) error {
	now := s.now()
	ids := make([]int, 0, len(ops))
	servers := make([]int, 0, len(ops))
	for _, o := range ops {
		ids = append(ids, o.ID)
		servers = append(servers, o.ServerID)
	}
	// One statement claims the first server and queues the rest, so a
	// rolling run's own first server does not block its queue.
	tx, err := db.DB.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit
	ok, err := query.StartServerOperations(tx, ids, servers, ack, move, now)
	if err != nil {
		return err
	}
	if !ok {
		// Lost a race: the plan was used or expired meanwhile, or another
		// operation is running or queued.
		if cur, err := query.GetServerOperation(db.DB, ops[0].ID); err == nil {
			if ve := PlanExpired(*cur, now); ve != nil {
				return ve
			}
		}
		return &VMError{Status: 409, Message: "another server operation is running or queued"}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.spawn(ops[0].ID)
	return nil
}

func (s *ServerOps) spawn(id int) {
	go func() {
		defer logger.Recover("server_ops", logger.F{"operation_id": id})
		s.run(context.Background(), id)
	}()
}

func (s *ServerOps) run(ctx context.Context, id int) {
	op, err := query.GetServerOperation(db.DB, id)
	if err != nil {
		logger.ErrorCtx(ctx, "server", "operation vanished", logger.F{"operation_id": id, "error": err})
		return
	}
	r := &opRun{op: op, report: map[string]any{}}
	_ = json.Unmarshal(op.Plan, &r.plan) // stored by CreatePlans; a bad row re-plans in drain_check
	r.accepted = r.plan
	if op.AcceptStatefulDowntime {
		// APL-1388: what the operator accepted goes down with the server.
		r.report["downtime"] = r.plan.Downtime
	}
	r.server, err = query.GetServerByID(db.DB, op.ServerID)
	if err != nil {
		s.finish(ctx, r, STEP_MAINTENANCE_ON, err)
		return
	}
	for _, step := range RunSteps(op.Kind, op.MoveStateless) {
		if r.noBoot && (step == STEP_HOST_REBOOT || step == STEP_HOST_RETURN) {
			s.record(ctx, r, step, "skipped", map[string]any{"reason": "nothing was installed"})
			continue
		}
		s.record(ctx, r, step, "started", nil)
		detail, err := s.doStep(ctx, r, step)
		if err != nil {
			s.record(ctx, r, step, "failed", map[string]any{"error": err.Error()})
			s.finish(ctx, r, step, err)
			return
		}
		s.record(ctx, r, step, "ok", detail)
	}
	s.finish(ctx, r, "", nil)
}

func (s *ServerOps) setMaintenance(serverID int, on bool) error {
	if !on {
		return query.SetServerMaintenance(db.DB, serverID, nil)
	}
	until := s.now().Add(12 * time.Hour)
	return query.SetServerMaintenance(db.DB, serverID, &until)
}

func (s *ServerOps) doStep(ctx context.Context, r *opRun, step string) (map[string]any, error) {
	sid := r.op.ServerID
	switch step {
	case STEP_MOVE_STACKS:
		return s.moveStacks(ctx, r)

	case STEP_MAINTENANCE_ON:
		return nil, s.setMaintenance(sid, true)

	case STEP_DRAIN_CHECK:
		others, err := rollingOthers(r.op)
		if err != nil {
			return nil, err
		}
		// Strict: anything still on the workers now (a stack the move step
		// left, or one added since) blocks, unless the run accepts stateful
		// downtime and the stored plan listed it (APL-1388).
		fresh, err := s.PlanFor(r.op.Kind, r.server, PlanOptions{Rolling: others, AcceptStatefulDowntime: r.op.AcceptStatefulDowntime})
		if err != nil {
			return nil, err
		}
		r.plan = fresh
		if msg := RunRefusal(fresh, r.op.AckUnmanagedVMs); msg != "" {
			return nil, errors.New(msg)
		}
		if msg := DowntimeRefusal(r.accepted, fresh); msg != "" {
			return nil, errors.New(msg)
		}
		if l := fresh.Licence; l != nil {
			r.licence = l
		}
		return map[string]any{"workers": len(fresh.Workers)}, nil

	case STEP_VM_SHUTDOWN:
		for _, pv := range r.plan.ManagedVMs {
			vm, err := query.GetVM(db.DB, pv.VMID)
			if err != nil {
				return nil, err
			}
			if vm.Status != structs.VM_ONLINE && vm.Status != structs.VM_PROVISIONING {
				continue
			}
			if err := s.VMs.Stop(ctx, VMActor{UserID: r.op.CreatedByUserID}, vm, false, int(dur(s.VMStopTimeout, 5*time.Minute).Seconds())); err != nil {
				return nil, fmt.Errorf("stop vm %s: %w", vm.Name, err)
			}
			r.stopped = append(r.stopped, vm.ID)
		}
		err := s.waitFor(ctx, dur(s.VMStopTimeout, 5*time.Minute)+time.Minute, func() (bool, error) {
			for _, id := range r.stopped {
				vm, err := query.GetVM(db.DB, id)
				if err != nil {
					return false, err
				}
				if vm.Status == structs.VM_FAILED {
					return false, fmt.Errorf("vm %s failed to stop: %s", vm.Name, derefStr(vm.Error))
				}
				if vm.Status != structs.VM_STOPPED {
					return false, nil
				}
			}
			return true, nil
		})
		if errors.Is(err, errTimeout) {
			err = errors.New("vms did not stop in time")
		}
		return map[string]any{"stopped_vm_ids": r.stopped}, err

	case STEP_UPDATES_INSTALL:
		ids := make([]string, 0, len(r.plan.Updates))
		for _, u := range r.plan.Updates {
			ids = append(ids, u.ID)
		}
		jid := newOpJobID(r.op.ID, "install")
		j, err := s.job(ctx, sid, socket.MsgUpdatesInstall, socket.UpdatesInstall{JobID: jid, IDs: ids},
			jid, dur(s.InstallTimeout, 3*time.Hour+15*time.Minute))
		return s.installResult(r, j, err)

	case STEP_LICENCE_REARM:
		jid := newOpJobID(r.op.ID, "rearm")
		j, err := s.job(ctx, sid, socket.MsgLicenceRearm, socket.LicenceRearm{JobID: jid}, jid, dur(s.RearmTimeout, 10*time.Minute))
		if err != nil {
			return nil, err
		}
		if j.Status != "succeeded" {
			return nil, fmt.Errorf("licence_rearm failed: %s", HostJobErrorText(j.Error))
		}
		return nil, nil

	case STEP_HOST_REBOOT:
		r.since = s.now()
		jid := newOpJobID(r.op.ID, "reboot")
		j, err := s.job(ctx, sid, socket.MsgHostReboot, socket.HostReboot{JobID: jid, Reason: r.op.Kind + " run " + r.op.PlanID}, jid, 5*time.Minute)
		if err != nil {
			return nil, err
		}
		if j.Status != "succeeded" {
			return nil, fmt.Errorf("host_reboot refused: %s", HostJobErrorText(j.Error))
		}
		// The restart is scheduled: see the agent go away.
		err = s.waitFor(ctx, dur(s.RebootDownTimeout, 15*time.Minute), func() (bool, error) { return !s.hostUp(sid), nil })
		if errors.Is(err, errTimeout) {
			return nil, errors.New("the host did not go down after host_reboot was scheduled")
		}
		return nil, err

	case STEP_HOST_RETURN:
		err := s.waitFor(ctx, dur(s.HostReturnTimeout, 30*time.Minute), func() (bool, error) { return s.hostUp(sid), nil })
		if errors.Is(err, errTimeout) {
			return nil, errors.New("the host agent did not reconnect in time")
		}
		return nil, err

	case STEP_VM_START:
		var workers []int
		for _, id := range r.stopped {
			vm, err := query.GetVM(db.DB, id)
			if err != nil {
				return nil, err
			}
			if vm.Status == structs.VM_STOPPED {
				if err := s.VMs.Start(ctx, VMActor{UserID: r.op.CreatedByUserID}, vm); err != nil {
					return nil, fmt.Errorf("start vm %s: %w", vm.Name, err)
				}
			}
			if vm.WorkerID != nil {
				workers = append(workers, *vm.WorkerID)
			}
		}
		err := s.waitFor(ctx, dur(s.VMReturnTimeout, 20*time.Minute), func() (bool, error) {
			for _, w := range workers {
				if !s.WorkerHub.IsConnected(w) {
					return false, nil
				}
			}
			return true, nil
		})
		if errors.Is(err, errTimeout) {
			return nil, errors.New("the vms' workers did not reconnect in time")
		}
		return map[string]any{"started_vm_ids": r.stopped, "workers": workers}, err

	case STEP_VERIFY:
		return s.verify(ctx, r)

	case STEP_MAINTENANCE_OFF:
		return nil, s.setMaintenance(sid, false)
	}
	return nil, fmt.Errorf("unknown step %s", step)
}

// moveStacks is the move_stacks step: re-plan with move_stateless and the
// stored plan's assignments pinned (APL-1389), refuse on any blocker (a
// stack it can't move, a managed database, unless the run accepts stateful
// downtime and the stored plan listed them), then move each will_move
// stack. A failed move ends the run failed_blocked before anything touches
// the host.
func (s *ServerOps) moveStacks(ctx context.Context, r *opRun) (map[string]any, error) {
	others, err := rollingOthers(r.op)
	if err != nil {
		return nil, err
	}
	fresh, err := s.PlanFor(r.op.Kind, r.server, PlanOptions{Rolling: others, MoveStateless: true,
		AcceptStatefulDowntime: r.op.AcceptStatefulDowntime, Pinned: PinnedMoves(r.accepted)})
	if err != nil {
		return nil, err
	}
	if msg := RunRefusal(fresh, r.op.AckUnmanagedVMs); msg != "" {
		return nil, errors.New(msg)
	}
	if msg := DowntimeRefusal(r.accepted, fresh); msg != "" {
		return nil, errors.New(msg)
	}
	moves := PlannedMoves(fresh)
	emit := func(status string, m StackMove, detail map[string]any) {
		f := logger.F{"operation_id": r.op.ID, "plan_id": r.op.PlanID, "kind": r.op.Kind, "server_id": r.op.ServerID,
			"stack_id": m.StackID, "stack": m.Name, "from_worker_id": m.FromWorker, "to_worker_id": m.ToWorker, "status": status}
		stepDetail := map[string]any{"stack_id": m.StackID, "stack": m.Name, "from_worker_id": m.FromWorker, "to_worker_id": m.ToWorker}
		if len(m.EphemeralVolumes) > 0 {
			// APL-1376: these start empty on the target.
			f["ephemeral_volumes"], stepDetail["ephemeral_volumes"] = m.EphemeralVolumes, m.EphemeralVolumes
		}
		for k, v := range detail {
			f[k] = v
			stepDetail[k] = v
		}
		stepStatus := map[string]string{"started": "started", "succeeded": "ok", "failed": "failed"}[status]
		if err := query.AppendServerOperationStep(db.DB, r.op.ID, query.OpStep{Step: "move_stack", Status: stepStatus, Detail: stepDetail, At: s.now()}); err != nil {
			logger.WarnCtx(ctx, "server", "could not record operation step", logger.F{"operation_id": r.op.ID, "error": err})
		}
		level := logger.LevelInfo
		if status == "failed" {
			level = logger.LevelWarn
		}
		logger.EventCtx(ctx, level, "server.patch.move."+status, "server", "stack move "+status, f)
	}
	initiator := fmt.Sprintf("server %s run %d (move_stateless)", r.op.Kind, r.op.ID)
	results, err := RunStackMoves(ctx, moves, s.mover(), r.op.CreatedByUserID, initiator,
		dur(s.MoveTimeout, 10*time.Minute), dur(s.Poll, 5*time.Second), emit)
	var moved []MoveResult
	for _, res := range results {
		if res.Status == "moved" {
			moved = append(moved, res)
		} else {
			r.report["move_failed"] = res
		}
	}
	if moved == nil {
		moved = []MoveResult{}
	}
	r.report["moved_stacks"] = moved
	return map[string]any{"planned": len(moves), "moved": len(moved)}, err
}

// PlannedMoves lists a plan's will_move stacks in worker, then stack order.
func PlannedMoves(p ServerOpPlan) []StackMove {
	out := []StackMove{}
	for _, w := range p.Workers {
		for _, st := range w.Stacks {
			if st.WillMove && st.MoveTarget != nil {
				out = append(out, StackMove{StackID: st.StackID, Name: st.Name, FromWorker: st.WorkerID,
					ToWorker: st.MoveTarget.WorkerID, ToName: st.MoveTarget.WorkerName, EphemeralVolumes: st.EphemeralVolumes})
			}
		}
	}
	return out
}

// installResult reads updates_install's detail.
func (s *ServerOps) installResult(r *opRun, j socket.HostJobStatus, err error) (map[string]any, error) {
	if err != nil {
		return nil, err
	}
	var res socket.UpdatesInstallResult
	_ = json.Unmarshal(j.Detail, &res) // detail is optional; an empty result reads as nothing installed
	r.report["installed"], r.report["failed"] = res.Installed, res.Failed
	detail := map[string]any{"installed": len(res.Installed), "failed": len(res.Failed), "reboot_required": res.RebootRequired}
	if j.Status != "succeeded" {
		if j.Error == socket.HostErrNothingToApply {
			r.noBoot = true
			return detail, nil
		}
		return detail, fmt.Errorf("updates_install failed: %s", HostJobErrorText(j.Error))
	}
	return detail, nil
}

// verify asks for a fresh updates report and checks it: a patch run reads
// back what is still pending; a rearm needs a later licence expiry.
func (s *ServerOps) verify(ctx context.Context, r *opRun) (map[string]any, error) {
	sid := r.op.ServerID
	if r.noBoot {
		return nil, nil
	}
	asked := s.now()
	if err := s.sendHost(sid, socket.NewCommand(ctx, socket.MsgHostRefresh, map[string]any{"what": "updates"})); err != nil {
		return nil, err
	}
	var st *structs.ServerUpdateStatus
	err := s.waitFor(ctx, dur(s.VerifyTimeout, 10*time.Minute), func() (bool, error) {
		got, err := query.GetServerUpdateStatus(db.DB, sid)
		if errors.Is(err, query.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		st = got
		return !got.UpdatedAt.Before(asked.Add(-time.Second)), nil
	})
	if errors.Is(err, errTimeout) {
		return nil, errors.New("the host did not report its updates after the reboot")
	}
	if err != nil {
		return nil, err
	}
	if r.op.Kind == OP_REARM {
		var l socket.HostLicence
		if json.Unmarshal(st.Licence, &l) != nil {
			return nil, errors.New("the host's licence report does not parse")
		}
		r.report["licence_after"] = l
		if msg := RearmVerified(r.licence, &l); msg != "" {
			return nil, errors.New(msg)
		}
		return map[string]any{"expires_at": l.ExpiresAt}, nil
	}
	updates, err := query.ListServerUpdates(db.DB, sid)
	if err != nil {
		return nil, err
	}
	still := []string{}
	want := map[string]bool{}
	for _, u := range r.plan.Updates {
		want[u.ID] = true
	}
	for _, u := range updates {
		if u.State == structs.UPDATE_STATE_PENDING && want[u.UpdateID] {
			still = append(still, u.UpdateID)
		}
	}
	r.report["still_pending"] = still
	return map[string]any{"still_pending": len(still)}, nil
}

// RearmVerified says why a rearm did not take ("" = it did): the licence
// must expire later than before the run.
func RearmVerified(before, after *socket.HostLicence) string {
	if after == nil || after.ExpiresAt == nil {
		return "the host reports no licence expiry after the rearm"
	}
	if before != nil && before.ExpiresAt != nil && !after.ExpiresAt.After(*before.ExpiresAt) {
		return "the licence expiry did not move: " + after.ExpiresAt.Format(time.RFC3339)
	}
	return ""
}

// finish ends a run: failedStep "" is success.
func (s *ServerOps) finish(ctx context.Context, r *opRun, failedStep string, cause error) {
	now := s.now()
	status := OPS_SUCCEEDED
	out := OpOutcome{MaintenanceOff: false}
	var msg *string
	if failedStep != "" {
		out = FailureOutcome(failedStep)
		status = out.Status
		m := cause.Error()
		msg = &m
		if out.RestartVMs && len(r.stopped) > 0 && s.hostUp(r.op.ServerID) {
			for _, id := range r.stopped {
				if vm, err := query.GetVM(db.DB, id); err == nil && vm.Status == structs.VM_STOPPED {
					if err := s.VMs.Start(ctx, VMActor{UserID: r.op.CreatedByUserID}, vm); err != nil {
						logger.WarnCtx(ctx, "server", "could not restart vm after a failed operation", logger.F{"vm_id": id, "error": err})
					}
				}
			}
			r.report["restarted_vm_ids"] = r.stopped
		}
		if out.MaintenanceOff {
			if err := s.setMaintenance(r.op.ServerID, false); err != nil {
				logger.WarnCtx(ctx, "server", "could not end maintenance", logger.F{"server_id": r.op.ServerID, "error": err})
			}
		}
		// A run blocked in move_stacks never turned maintenance on.
		r.report["maintenance_left_on"] = !out.MaintenanceOff && failedStep != STEP_MOVE_STACKS
	}
	r.report["status"] = status
	b, _ := json.Marshal(r.report) // map of plain values always marshals
	if err := query.UpdateServerOperation(db.DB, r.op.ID, query.OpUpdate{Status: &status, Error: msg, Report: b, FinishedAt: &now}); err != nil {
		logger.ErrorCtx(ctx, "server", "could not finish operation", logger.F{"operation_id": r.op.ID, "error": err})
	}
	level := logger.LevelInfo
	f := logger.F{"operation_id": r.op.ID, "plan_id": r.op.PlanID, "kind": r.op.Kind, "server_id": r.op.ServerID, "status": status}
	if failedStep != "" {
		level = logger.LevelError
		f["failed_step"], f["error"], f["priority"] = failedStep, *msg, out.Priority
	}
	logger.EventCtx(ctx, level, "server.patch.finished", "server", "server operation "+status, f)
	details, _ := json.Marshal(f) // plain values
	d := string(details)
	oid := r.op.ServerID
	if err := query.CreateAuditLog(db.DB, query.CreateAuditLogRequest{UserID: r.op.CreatedByUserID, Action: r.op.Kind + "_" + status,
		ResourceType: "server", ResourceID: &oid, Details: &d}); err != nil {
		logger.WarnCtx(ctx, "server", "operation audit write failed", logger.F{"operation_id": r.op.ID, "error": err})
	}

	// Rolling: the next server only after a success; a failure cancels the rest.
	if r.op.RollingID == nil {
		return
	}
	if status != OPS_SUCCEEDED {
		if err := query.CancelQueuedOperations(db.DB, *r.op.RollingID, "server "+strconv.Itoa(r.op.ServerID)+" ended "+status, now); err != nil {
			logger.ErrorCtx(ctx, "server", "could not cancel the rolling run", logger.F{"rolling_id": *r.op.RollingID, "error": err})
		}
		return
	}
	next, err := query.NextQueuedOperation(db.DB, *r.op.RollingID)
	if err != nil {
		return
	}
	if ok, err := query.PromoteQueuedOperation(db.DB, next.ID, next.ServerID, s.now()); err == nil && ok {
		s.spawn(next.ID)
	}
}

// Recover marks operations a restarted API was running as interrupted
// (maintenance stays on) and emits a P1 event for each.
func (s *ServerOps) Recover(ctx context.Context) {
	ops, err := query.InterruptRunningOperations(db.DB, s.now())
	if err != nil {
		logger.ErrorCtx(ctx, "server", "could not recover server operations", logger.F{"error": err})
		return
	}
	for _, o := range ops {
		logger.EventCtx(ctx, logger.LevelError, "server.patch.finished", "server", "server operation interrupted by an api restart", logger.F{
			"operation_id": o.ID, "server_id": o.ServerID, "kind": o.Kind, "status": OPS_INTERRUPTED, "step": derefStr(o.Step), "priority": "P1",
		})
	}
}
