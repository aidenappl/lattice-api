package routers

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/structs"
)

func fp(f float64) *float64 { return &f }

// moveFixture: planFixture with stacks on worker 100 and free memory on the
// candidate workers (w3 has the most).
func moveFixture() ServerOpPlanInput {
	in := planFixture()
	for i := range in.Workers {
		switch in.Workers[i].ID {
		case 200:
			in.Workers[i].FreeMemoryMB = fp(2048)
		case 300:
			in.Workers[i].FreeMemoryMB = fp(8192)
		}
	}
	in.Stacks[100] = []structs.Stack{
		{ID: 1, Name: "web", ComposeYAML: sp("services:\n  web:\n    image: nginx\n")},
		{ID: 3, Name: "pinned", PlacementConstraints: sp(`{"zone":"a"}`)},
	}
	return in
}

func TestPlanMoveStatelessChoosesTargetsAndUnblocks(t *testing.T) {
	in := moveFixture()
	in.MoveStateless = true
	p := BuildServerOpPlan(in)
	if !p.MoveStateless || !p.Ready || RunRefusal(p, true) != "" {
		t.Fatalf("movable stacks don't block a move_stateless plan: ready=%v blockers=%v", p.Ready, p.Blockers)
	}
	st := map[string]PlanStack{}
	for _, s := range p.Workers[0].Stacks {
		st[s.Name] = s
	}
	if !st["web"].WillMove || st["web"].MoveTarget == nil || st["web"].MoveTarget.WorkerID != 300 {
		t.Errorf("web moves to w3 (most free memory): %+v", st["web"])
	}
	if !st["pinned"].WillMove || st["pinned"].MoveTarget.WorkerID != 200 {
		t.Errorf("pinned can only go to w2: %+v", st["pinned"])
	}
	moves := PlannedMoves(p)
	if m := moves[0]; len(moves) != 2 || m.StackID != 1 || m.Name != "web" || m.FromWorker != 100 || m.ToWorker != 300 || m.ToName != "w3" || len(m.EphemeralVolumes) != 0 {
		t.Errorf("planned moves %+v", moves)
	}

	// The same input without the flag: unchanged, nothing will move.
	in.MoveStateless = false
	p = BuildServerOpPlan(in)
	if p.Ready || len(p.Blockers) != 2 || len(PlannedMoves(p)) != 0 || p.Workers[0].Stacks[0].WillMove {
		t.Errorf("without move_stateless every stack blocks: %v", p.Blockers)
	}
}

// Stacks that can't move (volumes, binds, records, no target) and managed
// databases still block a move_stateless plan: the run answers 409.
func TestPlanMoveStatelessStillBlocksUnmovable(t *testing.T) {
	cases := []struct {
		name  string
		stack structs.Stack
		extra []string
		want  string
	}{
		{"named volume", structs.Stack{ID: 2, Name: "db", ComposeYAML: sp("services:\n  db:\n    image: postgres\n    volumes: [data:/var/lib]\nvolumes:\n  data: {}\n")}, nil, "named volumes"},
		{"bind mount", structs.Stack{ID: 2, Name: "files", ComposeYAML: sp("services:\n  app:\n    image: x\n    volumes:\n      - ./data:/data\n")}, nil, "service app bind-mounts ./data"},
		{"long-form bind", structs.Stack{ID: 2, Name: "files", ComposeYAML: sp("services:\n  app:\n    image: x\n    volumes:\n      - type: bind\n        source: /srv\n        target: /srv\n")}, nil, "service app bind-mounts /srv"},
		// APL-1376: a bind mount at a spool path still blocks; so does an
		// ephemeral-path volume labelled "false".
		{"bind at a spool path", structs.Stack{ID: 2, Name: "spoolbind", ComposeYAML: sp("services:\n  app:\n    image: x\n    volumes:\n      - /srv/spool:/var/lib/monitor-spool\n")}, nil, "bind-mounts /srv/spool"},
		{"spool opted out", structs.Stack{ID: 2, Name: "keep", ComposeYAML: sp("services:\n  app:\n    image: x\n    volumes: [spool:/var/lib/monitor-spool]\nvolumes:\n  spool:\n    labels:\n      lattice.ephemeral: \"false\"\n")}, nil, "named volumes: spool"},
		{"container volume record", structs.Stack{ID: 2, Name: "legacy"}, []string{"container legacy-app mounts volumes"}, "container legacy-app mounts volumes"},
		{"stopped on purpose", structs.Stack{ID: 2, Name: "off"}, []string{"stopped on purpose: moving it would start it"}, "stopped on purpose"},
		{"no target", structs.Stack{ID: 2, Name: "nowhere", PlacementConstraints: sp(`{"zone":"z"}`)}, nil, "no connected worker"},
		{"compose does not parse", structs.Stack{ID: 2, Name: "bad", ComposeYAML: sp("services: [")}, nil, "compose does not parse"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := moveFixture()
			in.MoveStateless = true
			in.Stacks[100] = append(in.Stacks[100], tc.stack)
			in.MoveBlockers = map[int][]string{tc.stack.ID: tc.extra}
			p := BuildServerOpPlan(in)
			if p.Ready || RunRefusal(p, true) == "" {
				t.Fatalf("an unmovable stack must block: %+v", p.Blockers)
			}
			if len(p.Blockers) != 1 || !strings.Contains(p.Blockers[0], "can't be moved automatically") || !strings.Contains(p.Blockers[0], tc.want) {
				t.Errorf("blockers %v, want one naming %q", p.Blockers, tc.want)
			}
			for _, s := range p.Workers[0].Stacks {
				if s.StackID == tc.stack.ID && (s.WillMove || s.MoveTarget != nil || s.Movable) {
					t.Errorf("%s must not move: %+v", tc.name, s)
				}
			}
			if len(PlannedMoves(p)) != 2 {
				t.Errorf("the movable stacks are still planned: %+v", PlannedMoves(p))
			}
		})
	}
	in := moveFixture()
	in.MoveStateless = true
	in.Databases[101] = []string{"pg-main"}
	if p := BuildServerOpPlan(in); p.Ready || !strings.Contains(strings.Join(p.Blockers, "|"), "managed database pg-main") {
		t.Errorf("a managed database still blocks: %v", p.Blockers)
	}
}

func TestChooseMoveTarget(t *testing.T) {
	tgt := func(id int, free *float64, rolling bool) PlanTarget {
		return PlanTarget{WorkerID: id, WorkerName: fmt.Sprint("w", id), FreeMemoryMB: free, InRollingSet: rolling}
	}
	cases := []struct {
		name    string
		targets []PlanTarget
		want    int // 0 = none
	}{
		{"most free memory", []PlanTarget{tgt(1, fp(100), false), tgt(2, fp(900), false), tgt(3, fp(500), false)}, 2},
		{"no metrics ranks last", []PlanTarget{tgt(1, nil, false), tgt(2, fp(1), false)}, 2},
		{"tie: lowest id", []PlanTarget{tgt(5, fp(100), false), tgt(4, fp(100), false)}, 4},
		{"no metrics anywhere: lowest id", []PlanTarget{tgt(9, nil, false), tgt(7, nil, false)}, 7},
		{"never a server in the rolling run", []PlanTarget{tgt(1, fp(9999), true), tgt(2, fp(1), false)}, 2},
		{"only rolling targets", []PlanTarget{tgt(1, fp(9999), true)}, 0},
		{"none", nil, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ChooseMoveTarget(tc.targets)
			if (got == nil) != (tc.want == 0) || (got != nil && got.WorkerID != tc.want) {
				t.Errorf("got %+v, want worker %d", got, tc.want)
			}
		})
	}
}

// fakeMover records calls in order.
type fakeMover struct {
	mu          sync.Mutex
	calls       []string
	connected   map[int]bool
	deployErr   map[int]error
	statuses    map[int][]string // per stack: statuses returned in turn
	removeErr   map[int]error
	workerOf    map[int]int
	deployments map[int]int // deployment id -> stack id
}

func newFakeMover() *fakeMover {
	return &fakeMover{connected: map[int]bool{100: true, 200: true, 300: true}, deployErr: map[int]error{},
		statuses: map[int][]string{}, removeErr: map[int]error{}, workerOf: map[int]int{}, deployments: map[int]int{}}
}

func (f *fakeMover) log(s string, a ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fmt.Sprintf(s, a...))
}

func (f *fakeMover) WorkerConnected(w int) bool { return f.connected[w] }
func (f *fakeMover) SetStackWorker(_ context.Context, stack, worker int) error {
	f.log("set %d->%d", stack, worker)
	f.mu.Lock()
	f.workerOf[stack] = worker
	f.mu.Unlock()
	return nil
}
func (f *fakeMover) Deploy(_ context.Context, stack int, _ *int, _ string) (int, error) {
	f.log("deploy %d", stack)
	if err := f.deployErr[stack]; err != nil {
		return 0, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	id := 1000 + stack
	f.deployments[id] = stack
	return id, nil
}
func (f *fakeMover) DeploymentStatus(_ context.Context, id int) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	stack := f.deployments[id]
	q := f.statuses[stack]
	if len(q) == 0 {
		return "deployed", nil
	}
	st := q[0]
	if len(q) > 1 {
		f.statuses[stack] = q[1:]
	}
	return st, nil
}
func (f *fakeMover) RemoveOldContainers(_ context.Context, worker, stack int) error {
	f.log("remove %d on %d", stack, worker)
	return f.removeErr[stack]
}

type emitted struct {
	status string
	stack  int
}

func runMoves(t *testing.T, f *fakeMover, moves []StackMove, timeout time.Duration) ([]MoveResult, error, []emitted) {
	t.Helper()
	var ev []emitted
	res, err := RunStackMoves(context.Background(), moves, f, nil, "test", timeout, time.Millisecond,
		func(status string, m StackMove, _ map[string]any) { ev = append(ev, emitted{status, m.StackID}) })
	return res, err, ev
}

var twoMoves = []StackMove{{StackID: 1, Name: "web", FromWorker: 100, ToWorker: 300, ToName: "w3"},
	{StackID: 3, Name: "pinned", FromWorker: 100, ToWorker: 200, ToName: "w2"}}

func TestRunStackMovesInOrder(t *testing.T) {
	forgetMovedAway(100, 1)
	forgetMovedAway(100, 3)
	f := newFakeMover()
	f.statuses[1] = []string{"deploying", "deploying", "deployed"}
	res, err, ev := runMoves(t, f, twoMoves, time.Minute)
	if err != nil || len(res) != 2 || res[0].Status != "moved" || res[1].Status != "moved" || res[0].DeploymentID != 1001 {
		t.Fatalf("moves: %+v %v", res, err)
	}
	want := []string{"set 1->300", "deploy 1", "remove 1 on 100", "set 3->200", "deploy 3", "remove 3 on 100"}
	if !slices.Equal(f.calls, want) {
		t.Errorf("calls %v, want %v (old containers removed only after the deploy is deployed)", f.calls, want)
	}
	if !slices.Equal(ev, []emitted{{"started", 1}, {"succeeded", 1}, {"started", 3}, {"succeeded", 3}}) {
		t.Errorf("events %v", ev)
	}
	if !StackMovedAwayFrom(100, 1) || StackMovedAwayFrom(300, 1) {
		t.Error("the source's reports about a moved stack are ignored, the target's are not")
	}
}

func TestRunStackMovesStopsAtTheFirstFailure(t *testing.T) {
	cases := []struct {
		name     string
		setup    func(f *fakeMover)
		stage    string
		reverted bool
		calls    []string
	}{
		{"deploy refused", func(f *fakeMover) { f.deployErr[3] = errors.New("worker is not connected") }, "deploy", true,
			[]string{"set 3->200", "deploy 3", "set 3->100"}},
		{"deployment failed", func(f *fakeMover) { f.statuses[3] = []string{"deploying", "failed"} }, "wait_deployed", true,
			[]string{"set 3->200", "deploy 3", "set 3->100"}},
		{"deployment timed out (left on the target)", func(f *fakeMover) { f.statuses[3] = []string{"deploying"} }, "wait_deployed", false,
			[]string{"set 3->200", "deploy 3"}},
		{"old containers not removed (moved, not reverted)", func(f *fakeMover) { f.removeErr[3] = errors.New("send failed") }, "remove_old", false,
			[]string{"set 3->200", "deploy 3", "remove 3 on 100"}},
		{"source disconnected: nothing touched", func(f *fakeMover) { f.connected[100] = false }, "precheck", false, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			forgetMovedAway(100, 3)
			f := newFakeMover()
			tc.setup(f)
			// pinned first, then web: web must never be attempted.
			res, err, ev := runMoves(t, f, []StackMove{twoMoves[1], twoMoves[0]}, 20*time.Millisecond)
			if err == nil || len(res) != 1 || res[0].Status != "failed" || res[0].Stage != tc.stage || res[0].WorkerReverted != tc.reverted {
				t.Fatalf("result %+v %v", res, err)
			}
			if !slices.Equal(f.calls, tc.calls) {
				t.Errorf("calls %v, want %v", f.calls, tc.calls)
			}
			if !slices.Equal(ev, []emitted{{"started", 3}, {"failed", 3}}) {
				t.Errorf("events %v", ev)
			}
			if tc.reverted && StackMovedAwayFrom(100, 3) {
				t.Error("a reverted stack's source reports count again")
			}
		})
	}
}

func TestRunStepsAndMoveOutcome(t *testing.T) {
	if got := RunSteps(OP_PATCH, false); !slices.Equal(got, OpSteps(OP_PATCH)) {
		t.Errorf("without move_stateless: %v", got)
	}
	got := RunSteps(OP_REARM, true)
	if got[0] != STEP_MOVE_STACKS || got[1] != STEP_MAINTENANCE_ON || len(got) != len(OpSteps(OP_REARM))+1 {
		t.Errorf("move_stacks runs first, before maintenance and any host step: %v", got)
	}
	o := FailureOutcome(STEP_MOVE_STACKS)
	if o.Status != OPS_BLOCKED || o.MaintenanceOff || o.RestartVMs || o.Priority != "P2" {
		t.Errorf("a failed move blocks the run without touching maintenance or VMs: %+v", o)
	}
}

func TestPlanExpired(t *testing.T) {
	now := time.Now()
	o := query.ServerOperation{ID: 7, PlanID: "p", ServerID: 1, Status: OPS_PLANNED, ExpiresAt: now.Add(time.Minute)}
	if PlanExpired(o, now) != nil {
		t.Error("a live planned plan runs")
	}
	if ve := PlanExpired(o, now.Add(2*time.Minute)); ve == nil || ve.Status != 409 || ve.Code != 4113 || ve.Data.(map[string]any)["code"] != "plan_expired" {
		t.Errorf("expired: %+v", ve)
	}
	o.Status = OPS_SUCCEEDED
	if ve := PlanExpired(o, now); ve == nil || ve.Data.(map[string]any)["reason"] != "used" {
		t.Errorf("used: %+v", ve)
	}
}
