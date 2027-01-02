//go:build integration

package routers

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/socket"
	"github.com/aidenappl/lattice-api/structs"
	"github.com/gorilla/mux"
)

// fakeHost answers the host commands a patch run sends, in order, and
// records them.
type fakeHost struct {
	t        *testing.T
	ops      *ServerOps
	serverID int

	mu       sync.Mutex
	sent     []string
	rebooted bool
	down     bool
}

func (h *fakeHost) send(serverID int, v any) error {
	env, ok := v.(socket.Envelope)
	if !ok {
		return fmt.Errorf("unexpected %T", v)
	}
	h.mu.Lock()
	h.sent = append(h.sent, env.Type)
	h.mu.Unlock()
	jobID, _ := env.Payload["job_id"].(string)
	switch env.Type {
	case socket.MsgUpdatesInstall:
		detail, _ := json.Marshal(socket.UpdatesInstallResult{RebootRequired: true, Installed: []socket.UpdateJobResult{{ID: "kb1", Result: "succeeded"}}})
		go h.ops.OnJobStatus(socket.HostJobStatus{JobID: jobID, Status: "succeeded", Detail: detail})
	case socket.MsgHostReboot:
		h.mu.Lock()
		h.rebooted = true
		h.mu.Unlock()
		go h.ops.OnJobStatus(socket.HostJobStatus{JobID: jobID, Status: "succeeded"})
	case socket.MsgHostRefresh:
		now := time.Now().UTC()
		if err := query.UpsertServerUpdateStatus(db.DB, serverID, structs.ServerUpdateStatus{CheckedAt: &now, CheckOK: true}); err != nil {
			h.t.Errorf("update status: %v", err)
		}
	}
	return nil
}

// connected: up, then down once after the reboot is scheduled, then up.
func (h *fakeHost) connected(int) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.rebooted && !h.down {
		h.down = true
		return false
	}
	return true
}

func (h *fakeHost) commands() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string{}, h.sent...)
}

// moveTestOps is a ServerOps over the test database with a fake host, a
// fake mover and a plan that has one stack to move until it has moved.
func moveTestOps(t *testing.T, f *fakeMover) (*ServerOps, *fakeHost, int) {
	t.Helper()
	guardDB(t)
	sid, err := query.CreateServer(db.DB, query.CreateServerRequest{Name: "sterling", Hostname: "sterling"})
	if err != nil {
		t.Fatal(err)
	}
	ops := &ServerOps{Mover: f, Poll: 5 * time.Millisecond, MoveTimeout: time.Second, HostReturnTimeout: 5 * time.Second,
		RebootDownTimeout: 5 * time.Second, VerifyTimeout: 5 * time.Second}
	host := &fakeHost{t: t, ops: ops, serverID: sid}
	ops.hostSend, ops.hostConnected = host.send, host.connected
	ops.plan = func(kind string, srv *structs.Server, rolling map[int]bool, move bool) (ServerOpPlan, error) {
		in := moveFixture()
		in.Server.ID, in.Server.Name = srv.ID, srv.Name
		in.Observed, in.LatticeVMs = nil, nil // no VMs to stop
		in.MoveStateless = move
		f.mu.Lock()
		defer f.mu.Unlock()
		// A stack the mover has pointed elsewhere is no longer on worker 100.
		left := []structs.Stack{}
		for _, st := range in.Stacks[100] {
			if w, ok := f.workerOf[st.ID]; !ok || w == 100 {
				left = append(left, st)
			}
		}
		in.Stacks[100] = left
		return BuildServerOpPlan(in), nil
	}
	return ops, host, sid
}

func runOpTo(t *testing.T, ops *ServerOps, sid int, move bool) *query.ServerOperation {
	t.Helper()
	srv, err := query.GetServerByID(db.DB, sid)
	if err != nil {
		t.Fatal(err)
	}
	planned, _, err := ops.CreatePlans(OP_PATCH, []*structs.Server{srv}, nil, move)
	if err != nil {
		t.Fatal(err)
	}
	if err := ops.Start(t.Context(), planned, true, move); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		op, err := query.GetServerOperation(db.DB, planned[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		if op.FinishedAt != nil {
			return op
		}
		if time.Now().After(deadline) {
			t.Fatalf("the run did not finish: %s step %v", op.Status, derefStr(op.Step))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func opSteps(t *testing.T, op *query.ServerOperation) []string {
	t.Helper()
	var steps []query.OpStep
	if err := json.Unmarshal(op.Steps, &steps); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, s := range steps {
		if s.Status != "started" {
			out = append(out, s.Step+":"+s.Status)
		}
	}
	return out
}

// A move_stateless run moves the stacks, then patches the host.
func TestPatchRunMovesThenPatches(t *testing.T) {
	forgetMovedAway(100, 1)
	forgetMovedAway(100, 3)
	f := newFakeMover()
	ops, host, sid := moveTestOps(t, f)
	op := runOpTo(t, ops, sid, true)
	if op.Status != OPS_SUCCEEDED || !op.MoveStateless {
		t.Fatalf("status %s (%v)", op.Status, derefStr(op.Error))
	}
	steps := opSteps(t, op)
	want := []string{"move_stack:ok", "move_stack:ok", "move_stacks:ok", "maintenance_on:ok", "drain_check:ok", "vm_shutdown:ok",
		"updates_install:ok", "host_reboot:ok", "host_return:ok", "vm_start:ok", "verify:ok", "maintenance_off:ok"}
	if strings.Join(steps, ",") != strings.Join(want, ",") {
		t.Errorf("steps\n got %v\nwant %v", steps, want)
	}
	if got := strings.Join(f.calls, ","); got != "set 1->300,deploy 1,remove 1 on 100,set 3->200,deploy 3,remove 3 on 100" {
		t.Errorf("mover calls %s", got)
	}
	if got := host.commands(); strings.Join(got, ",") != "updates_install,host_reboot,host_refresh" {
		t.Errorf("host commands %v", got)
	}
	var report struct {
		Moved []MoveResult `json:"moved_stacks"`
	}
	if err := json.Unmarshal(op.Report, &report); err != nil || len(report.Moved) != 2 || report.Moved[0].ToWorker != 300 {
		t.Errorf("report %s (%v)", op.Report, err)
	}
}

// A failed move ends the run failed_blocked before maintenance or any host
// command; the stack moved first stays moved.
func TestPatchRunMoveFailureBlocksBeforeTheHost(t *testing.T) {
	forgetMovedAway(100, 1)
	forgetMovedAway(100, 3)
	f := newFakeMover()
	f.statuses[3] = []string{"failed"}
	ops, host, sid := moveTestOps(t, f)
	op := runOpTo(t, ops, sid, true)
	if op.Status != OPS_BLOCKED {
		t.Fatalf("status %s, want %s", op.Status, OPS_BLOCKED)
	}
	if got := host.commands(); len(got) != 0 {
		t.Errorf("no host command may be sent: %v", got)
	}
	srv, err := query.GetServerByID(db.DB, sid)
	if err != nil || srv.MaintenanceUntil != nil {
		t.Errorf("maintenance was never turned on: %+v %v", srv.MaintenanceUntil, err)
	}
	if got := opSteps(t, op); strings.Join(got, ",") != "move_stack:ok,move_stack:failed,move_stacks:failed" {
		t.Errorf("steps %v", got)
	}
	var report struct {
		Moved     []MoveResult `json:"moved_stacks"`
		Failed    MoveResult   `json:"move_failed"`
		MaintLeft bool         `json:"maintenance_left_on"`
	}
	if err := json.Unmarshal(op.Report, &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Moved) != 1 || report.Moved[0].StackID != 1 || report.Failed.StackID != 3 || !report.Failed.WorkerReverted || report.MaintLeft {
		t.Errorf("report %s", op.Report)
	}
	if f.workerOf[1] != 300 {
		t.Errorf("the stack already moved stays moved: worker %d", f.workerOf[1])
	}
}

// APL-1376: a stack whose only volume is a monitor spool moves with the
// others, and the run's report names the volume recreated empty.
func TestPatchRunMovesEphemeralVolumeStacks(t *testing.T) {
	for _, id := range []int{1, 3, 5} {
		forgetMovedAway(100, id)
	}
	f := newFakeMover()
	ops, _, sid := moveTestOps(t, f)
	forta := structs.Stack{ID: 5, Name: "Forta", ComposeYAML: sp("services:\n  forta:\n    image: x\n    volumes:\n      - forta-monitor-spool:/var/lib/monitor-spool\nvolumes:\n  forta-monitor-spool:\n")}
	ops.plan = func(kind string, srv *structs.Server, rolling map[int]bool, move bool) (ServerOpPlan, error) {
		in := moveFixture()
		in.Server.ID, in.Server.Name, in.MoveStateless = srv.ID, srv.Name, move
		in.Observed, in.LatticeVMs = nil, nil
		f.mu.Lock()
		defer f.mu.Unlock()
		left := []structs.Stack{}
		for _, st := range append(in.Stacks[100], forta) {
			if w, ok := f.workerOf[st.ID]; !ok || w == 100 {
				left = append(left, st)
			}
		}
		in.Stacks[100] = left
		return BuildServerOpPlan(in), nil
	}
	op := runOpTo(t, ops, sid, true)
	if op.Status != OPS_SUCCEEDED {
		t.Fatalf("status %s (%v)", op.Status, derefStr(op.Error))
	}
	var report struct {
		Moved []MoveResult `json:"moved_stacks"`
	}
	if err := json.Unmarshal(op.Report, &report); err != nil || len(report.Moved) != 3 {
		t.Fatalf("report %s (%v)", op.Report, err)
	}
	for _, m := range report.Moved {
		if m.StackID == 5 && (m.Status != "moved" || len(m.EphemeralVolumes) != 1 || m.EphemeralVolumes[0] != "forta-monitor-spool") {
			t.Errorf("Forta's move: %+v", m)
		}
	}
	if !strings.Contains(strings.ReplaceAll(string(op.Report), " ", ""), `"ephemeral_volumes":["forta-monitor-spool"]`) {
		t.Errorf("report JSON: %s", op.Report)
	}
	// MariaDB stores JSON with its own spacing.
	if !strings.Contains(strings.ReplaceAll(string(op.Steps), " ", ""), `"ephemeral_volumes":["forta-monitor-spool"]`) {
		t.Errorf("the move_stack step names the volume: %s", op.Steps)
	}
}

// Stacks that can't move still refuse the run with 409, flag or not.
func TestPatchRunRefusesUnmovableStacks(t *testing.T) {
	f := newFakeMover()
	ops, host, sid := moveTestOps(t, f)
	ops.plan = func(kind string, srv *structs.Server, rolling map[int]bool, move bool) (ServerOpPlan, error) {
		in := moveFixture()
		in.Server.ID, in.Server.Name, in.MoveStateless = srv.ID, srv.Name, move
		in.Observed, in.LatticeVMs = nil, nil
		in.Stacks[100] = append(in.Stacks[100], structs.Stack{ID: 2, Name: "db",
			ComposeYAML: sp("services:\n  db:\n    image: postgres\n    volumes: [data:/var/lib]\nvolumes:\n  data: {}\n")})
		return BuildServerOpPlan(in), nil
	}
	srv, err := query.GetServerByID(db.DB, sid)
	if err != nil {
		t.Fatal(err)
	}
	for _, move := range []bool{true, false} {
		planned, _, err := ops.CreatePlans(OP_PATCH, []*structs.Server{srv}, nil, move)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := json.Marshal(map[string]any{"plan_id": planned[0].PlanID, "confirm_name": "sterling", "ack_unmanaged_vms": true, "move_stateless": move})
		req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/admin/servers/%d/patch", sid), bytes.NewReader(body))
		req = mux.SetURLVars(req, map[string]string{"id": fmt.Sprint(sid)})
		w := httptest.NewRecorder()
		ops.HandleRunPatch(w, req)
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "db") {
			t.Errorf("move_stateless=%v: %d %s", move, w.Code, w.Body.String())
		}
	}
	if len(f.calls) != 0 || len(host.commands()) != 0 {
		t.Errorf("a refused run moves nothing and sends nothing: %v %v", f.calls, host.commands())
	}
}

// Every run route answers an expired or used plan with 409, error_code 4113,
// data.code plan_expired.
func TestRunRoutesAnswerPlanExpired(t *testing.T) {
	f := newFakeMover()
	ops, host, sid := moveTestOps(t, f)
	sid2, err := query.CreateServer(db.DB, query.CreateServerRequest{Name: "copper", Hostname: "copper"})
	if err != nil {
		t.Fatal(err)
	}
	srv, _ := query.GetServerByID(db.DB, sid)
	srv2, _ := query.GetServerByID(db.DB, sid2)
	type resp struct {
		ErrorCode int `json:"error_code"`
		Data      struct {
			Code   string `json:"code"`
			Reason string `json:"reason"`
		} `json:"data"`
	}
	call := func(h http.HandlerFunc, path string, vars map[string]string, body map[string]any) (int, resp) {
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
		if vars != nil {
			req = mux.SetURLVars(req, vars)
		}
		w := httptest.NewRecorder()
		h(w, req)
		var out resp
		_ = json.Unmarshal(w.Body.Bytes(), &out) // checked through the fields below
		return w.Code, out
	}
	check := func(name string, code int, out resp, reason string) {
		t.Helper()
		if code != http.StatusConflict || out.ErrorCode != 4113 || out.Data.Code != "plan_expired" || out.Data.Reason != reason {
			t.Errorf("%s: %d %+v", name, code, out)
		}
	}
	later := func() time.Time { return time.Now().Add(48 * time.Hour) }

	for _, kind := range []string{OP_PATCH, OP_REARM} {
		h := ops.HandleRunPatch
		if kind == OP_REARM {
			h = ops.HandleRunRearm
		}
		planned, _, err := ops.CreatePlans(kind, []*structs.Server{srv}, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		body := map[string]any{"plan_id": planned[0].PlanID, "confirm_name": "sterling", "ack_unmanaged_vms": true}
		vars := map[string]string{"id": fmt.Sprint(sid)}
		ops.Now = later
		code, out := call(h, "/x", vars, body)
		check(kind+" expired", code, out, "expired")
		ops.Now = nil
		st := OPS_CANCELLED
		if err := query.UpdateServerOperation(db.DB, planned[0].ID, query.OpUpdate{Status: &st}); err != nil {
			t.Fatal(err)
		}
		code, out = call(h, "/x", vars, body)
		check(kind+" used", code, out, "used")
	}

	planned, _, err := ops.CreatePlans(OP_PATCH, []*structs.Server{srv, srv2}, nil, false)
	if err != nil || planned[0].RollingID == nil {
		t.Fatalf("rolling plan: %v", err)
	}
	body := map[string]any{"rolling_id": *planned[0].RollingID, "confirm_names": []string{"sterling", "copper"}, "ack_unmanaged_vms": true}
	ops.Now = later
	code, out := call(ops.HandleRunRollingPatch, "/x", nil, body)
	check("rolling expired", code, out, "expired")
	ops.Now = nil
	st := OPS_CANCELLED
	if err := query.UpdateServerOperation(db.DB, planned[1].ID, query.OpUpdate{Status: &st}); err != nil {
		t.Fatal(err)
	}
	code, out = call(ops.HandleRunRollingPatch, "/x", nil, body)
	check("rolling used", code, out, "used")

	// Lost race: the plan expires between the route's check and the claim.
	planned, _, err = ops.CreatePlans(OP_PATCH, []*structs.Server{srv}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	ops.Now = later
	var ve *VMError
	if err := ops.Start(t.Context(), planned, true, false); !errors.As(err, &ve) || ve.Code != 4113 {
		t.Errorf("Start on an expired plan: %v", err)
	}
	ops.Now = nil
	if len(f.calls) != 0 || len(host.commands()) != 0 {
		t.Errorf("nothing ran: %v %v", f.calls, host.commands())
	}
}
