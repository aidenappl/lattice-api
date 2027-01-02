//go:build integration

package routers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/structs"
	"github.com/gorilla/mux"
)

// APL-1388 / APL-1389 run paths: accept_stateful_downtime and pinned move
// targets, over the test database with the fake host and mover.

// downtimeWorld is what the plan closure reads; tests change it between
// planning and running.
type downtimeWorld struct {
	mu        sync.Mutex
	databases []string // managed databases on worker 101
	w2Free    float64
}

// downtimeOps: moveTestOps whose plan also has an unmovable stack (db, on
// worker 100) and the world's managed databases on worker 101.
func downtimeOps(t *testing.T, f *fakeMover, world *downtimeWorld) (*ServerOps, *fakeHost, int) {
	t.Helper()
	ops, host, sid := moveTestOps(t, f)
	ops.plan = func(kind string, srv *structs.Server, o PlanOptions) (ServerOpPlan, error) {
		in := moveFixture()
		in.Kind = kind
		in.Server.ID, in.Server.Name = srv.ID, srv.Name
		in.Observed, in.LatticeVMs = nil, nil
		o.Apply(&in)
		world.mu.Lock()
		in.Databases[101] = append([]string{}, world.databases...)
		if world.w2Free > 0 {
			in.Workers[2].FreeMemoryMB = fp(world.w2Free)
		}
		world.mu.Unlock()
		f.mu.Lock()
		defer f.mu.Unlock()
		left := []structs.Stack{}
		for _, st := range append(in.Stacks[100], structs.Stack{ID: 2, Name: "db",
			ComposeYAML: sp("services:\n  db:\n    image: postgres\n    volumes: [data:/var/lib]\nvolumes:\n  data: {}\n")}) {
			if w, ok := f.workerOf[st.ID]; !ok || w == 100 {
				left = append(left, st)
			}
		}
		in.Stacks[100] = left
		return BuildServerOpPlan(in), nil
	}
	return ops, host, sid
}

type runResp struct {
	ErrorCode int `json:"error_code"`
	Data      struct {
		Code     string         `json:"code"`
		Refusals map[string]any `json:"refusals"`
	} `json:"data"`
}

func postRun(t *testing.T, ops *ServerOps, sid int, body map[string]any) (int, runResp, string) {
	t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/admin/servers/%d/patch", sid), bytes.NewReader(b))
	req = mux.SetURLVars(req, map[string]string{"id": fmt.Sprint(sid)})
	w := httptest.NewRecorder()
	ops.HandleRunPatch(w, req)
	var out runResp
	_ = json.Unmarshal(w.Body.Bytes(), &out) // read through the fields
	return w.Code, out, w.Body.String()
}

func waitFinished(t *testing.T, id int) *query.ServerOperation {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		op, err := query.GetServerOperation(db.DB, id)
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

func planOne(t *testing.T, ops *ServerOps, sid int, move, accept bool) query.ServerOperation {
	t.Helper()
	srv, err := query.GetServerByID(db.DB, sid)
	if err != nil {
		t.Fatal(err)
	}
	planned, _, err := ops.CreatePlans(OP_PATCH, []*structs.Server{srv}, nil, move, accept)
	if err != nil {
		t.Fatal(err)
	}
	return planned[0]
}

// A plan with accept_stateful_downtime runs with the unmovable stack and
// the managed database left to go down with the server; the flag is stored
// on the plan and a run must match it.
func TestPatchRunAcceptsStatefulDowntime(t *testing.T) {
	for _, id := range []int{1, 2, 3} {
		forgetMovedAway(100, id)
	}
	f := newFakeMover()
	world := &downtimeWorld{databases: []string{"SNSDB"}}
	ops, host, sid := downtimeOps(t, f, world)

	// Planned without the flag: blocked, and the run can't add it.
	plain := planOne(t, ops, sid, true, false)
	code, out, body := postRun(t, ops, sid, map[string]any{"plan_id": plain.PlanID, "confirm_name": "sterling", "move_stateless": true,
		"accept_stateful_downtime": true})
	if code != http.StatusConflict || out.ErrorCode != ErrCodeServerPlanMismatch || out.Data.Code != "plan_mismatch" {
		t.Fatalf("adding the flag at run time: %d %s", code, body)
	}
	code, _, body = postRun(t, ops, sid, map[string]any{"plan_id": plain.PlanID, "confirm_name": "sterling", "move_stateless": true})
	if code != http.StatusConflict || !strings.Contains(body, "managed database SNSDB") || !strings.Contains(body, "stack db is on worker vm10") {
		t.Fatalf("without the flag the stateful items block: %d %s", code, body)
	}

	op := planOne(t, ops, sid, true, true)
	stored, err := query.GetServerOperationByPlan(db.DB, op.PlanID)
	if err != nil || !stored.AcceptStatefulDowntime || !strings.Contains(strings.ReplaceAll(string(stored.Plan), " ", ""), `"requires_downtime_ack":true`) {
		t.Fatalf("the flag is stored with the plan: %+v %v", stored, err)
	}
	code, out, body = postRun(t, ops, sid, map[string]any{"plan_id": op.PlanID, "confirm_name": "sterling", "move_stateless": true})
	if code != http.StatusConflict || out.ErrorCode != ErrCodeServerPlanMismatch {
		t.Fatalf("dropping the flag at run time: %d %s", code, body)
	}
	if len(f.calls) != 0 || len(host.commands()) != 0 {
		t.Fatalf("refused runs touch nothing: %v %v", f.calls, host.commands())
	}

	code, _, body = postRun(t, ops, sid, map[string]any{"plan_id": op.PlanID, "confirm_name": "sterling", "move_stateless": true,
		"accept_stateful_downtime": true})
	if code != http.StatusOK {
		t.Fatalf("the accepted plan runs: %d %s", code, body)
	}
	done := waitFinished(t, op.ID)
	if done.Status != OPS_SUCCEEDED {
		t.Fatalf("status %s (%v) steps %v", done.Status, derefStr(done.Error), opSteps(t, done))
	}
	if got := strings.Join(f.calls, ","); got != "set 1->300,deploy 1,remove 1 on 100,set 3->200,deploy 3,remove 3 on 100" {
		t.Errorf("the movable stacks still move: %s", got)
	}
	if _, moved := f.workerOf[2]; moved {
		t.Error("the unmovable stack stays")
	}
	var report struct {
		Downtime []PlanDowntime `json:"downtime"`
	}
	if err := json.Unmarshal(done.Report, &report); err != nil || len(report.Downtime) != 2 || report.Downtime[0].Name != "db" || report.Downtime[1].Name != "SNSDB" {
		t.Errorf("the report names what went down: %s (%v)", done.Report, err)
	}
	if got := host.commands(); strings.Join(got, ",") != "updates_install,host_reboot,host_refresh" {
		t.Errorf("host commands %v", got)
	}
}

// Something stateful that appears after the accepted plan refuses the run:
// at the run route, and (if it appears after the run starts) in
// move_stacks or drain_check.
func TestPatchRunRefusesUnacceptedDowntime(t *testing.T) {
	for _, id := range []int{1, 2, 3} {
		forgetMovedAway(100, id)
	}
	f := newFakeMover()
	world := &downtimeWorld{databases: []string{"SNSDB"}}
	ops, host, sid := downtimeOps(t, f, world)
	addGeo := func(on bool) {
		world.mu.Lock()
		defer world.mu.Unlock()
		world.databases = []string{"SNSDB"}
		if on {
			world.databases = append(world.databases, "GEODB")
		}
	}

	op := planOne(t, ops, sid, true, true)
	addGeo(true)
	code, _, body := postRun(t, ops, sid, map[string]any{"plan_id": op.PlanID, "confirm_name": "sterling", "move_stateless": true,
		"accept_stateful_downtime": true})
	if code != http.StatusConflict || !strings.Contains(body, "database GEODB on worker bare") || !strings.Contains(body, "did not list") {
		t.Fatalf("the route refuses new downtime: %d %s", code, body)
	}

	for _, move := range []bool{true, false} {
		addGeo(false)
		op := planOne(t, ops, sid, move, true)
		addGeo(true)
		if err := ops.Start(t.Context(), []query.ServerOperation{op}, true, move); err != nil {
			t.Fatal(err)
		}
		done := waitFinished(t, op.ID)
		failed := STEP_DRAIN_CHECK
		if move {
			failed = STEP_MOVE_STACKS
		}
		if done.Status != OPS_BLOCKED || !strings.Contains(derefStr(done.Error), "GEODB") || !strings.Contains(strings.Join(opSteps(t, done), ","), failed+":failed") {
			t.Errorf("move_stateless=%v: %s %v %v", move, done.Status, derefStr(done.Error), opSteps(t, done))
		}
	}
	if len(f.calls) != 0 || len(host.commands()) != 0 {
		t.Errorf("nothing moved, no host command: %v %v", f.calls, host.commands())
	}
}

// APL-1389: the run moves each stack where the stored plan said, even when
// the targets' free memory changed since.
func TestPatchRunUsesPlannedTargets(t *testing.T) {
	for _, id := range []int{1, 3} {
		forgetMovedAway(100, id)
	}
	f := newFakeMover()
	world := &downtimeWorld{}
	ops, _, sid := moveTestOps(t, f)
	ops.plan = func(kind string, srv *structs.Server, o PlanOptions) (ServerOpPlan, error) {
		in := moveFixture()
		in.Server.ID, in.Server.Name = srv.ID, srv.Name
		in.Observed, in.LatticeVMs = nil, nil
		o.Apply(&in)
		world.mu.Lock()
		if world.w2Free > 0 {
			in.Workers[2].FreeMemoryMB = fp(world.w2Free)
		}
		world.mu.Unlock()
		f.mu.Lock()
		defer f.mu.Unlock()
		left := []structs.Stack{}
		for _, st := range in.Stacks[100] {
			if w, ok := f.workerOf[st.ID]; !ok || w == 100 {
				left = append(left, st)
			}
		}
		in.Stacks[100] = left
		return BuildServerOpPlan(in), nil
	}
	op := planOne(t, ops, sid, true, false)
	var p ServerOpPlan
	if err := json.Unmarshal(op.Plan, &p); err != nil || PinnedMoves(p)[1] != 300 {
		t.Fatalf("the plan sends web to w3: %v %v", PinnedMoves(p), err)
	}
	// Now w2 has far more room: a fresh plan would pick it for web.
	world.mu.Lock()
	world.w2Free = 64000
	world.mu.Unlock()
	if err := ops.Start(t.Context(), []query.ServerOperation{op}, true, true); err != nil {
		t.Fatal(err)
	}
	done := waitFinished(t, op.ID)
	if done.Status != OPS_SUCCEEDED {
		t.Fatalf("status %s (%v)", done.Status, derefStr(done.Error))
	}
	if !strings.HasPrefix(strings.Join(f.calls, ","), "set 1->300,") {
		t.Errorf("web goes where the plan said (w3): %v", f.calls)
	}
}

// The plan routes take accept_stateful_downtime in the body or the query,
// single and rolling, and store it on every plan.
func TestPlanRoutesStoreAcceptStatefulDowntime(t *testing.T) {
	f := newFakeMover()
	world := &downtimeWorld{databases: []string{"SNSDB"}}
	ops, _, sid := downtimeOps(t, f, world)
	sid2, err := query.CreateServer(db.DB, query.CreateServerRequest{Name: "copper", Hostname: "copper"})
	if err != nil {
		t.Fatal(err)
	}
	type planResp struct {
		Data struct {
			Accept bool `json:"accept_stateful_downtime"`
			Plans  []struct {
				PlanID string       `json:"plan_id"`
				Plan   ServerOpPlan `json:"plan"`
			} `json:"plans"`
		} `json:"data"`
	}
	call := func(h http.HandlerFunc, path string, vars map[string]string, body any) planResp {
		t.Helper()
		var rd *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		} else {
			rd = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(http.MethodPost, path, rd)
		if vars != nil {
			req = mux.SetURLVars(req, vars)
		}
		w := httptest.NewRecorder()
		h(w, req)
		var out planResp
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &out) != nil {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
		return out
	}
	check := func(name string, out planResp, want bool, n int) {
		t.Helper()
		if out.Data.Accept != want || len(out.Data.Plans) != n {
			t.Fatalf("%s: %+v", name, out.Data)
		}
		for _, pl := range out.Data.Plans {
			op, err := query.GetServerOperationByPlan(db.DB, pl.PlanID)
			if err != nil || op.AcceptStatefulDowntime != want || pl.Plan.AcceptStatefulDowntime != want || !pl.Plan.RequiresDowntimeAck {
				t.Errorf("%s: stored %+v plan accept=%v ack=%v (%v)", name, op, pl.Plan.AcceptStatefulDowntime, pl.Plan.RequiresDowntimeAck, err)
			}
		}
	}
	vars := map[string]string{"id": fmt.Sprint(sid)}
	check("body", call(ops.HandlePlanPatch, "/admin/servers/x/patch/plan", vars, map[string]any{"accept_stateful_downtime": true}), true, 1)
	check("query", call(ops.HandlePlanPatch, "/admin/servers/x/patch/plan?accept_stateful_downtime=true&move_stateless=true", vars, nil), true, 1)
	check("neither", call(ops.HandlePlanPatch, "/admin/servers/x/patch/plan", vars, nil), false, 1)
	rolling := call(ops.HandlePlanRollingPatch, "/admin/servers/patch/plan", nil,
		map[string]any{"server_ids": []int{sid, sid2}, "move_stateless": true, "accept_stateful_downtime": true})
	check("rolling", rolling, true, 2)
	if !rolling.Data.Plans[0].Plan.MoveStateless {
		t.Error("the rolling body still carries move_stateless")
	}
}
