package routers

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/structs"
)

// limStack is a one-service stack with a compose memory limit (MB).
func limStack(id int, name string, mb int) structs.Stack {
	return structs.Stack{ID: id, Name: name, ComposeYAML: sp(fmt.Sprintf("services:\n  app:\n    image: x\n    mem_limit: %dm\n", mb))}
}

// stacksByID indexes a plan's stacks.
func stacksByID(p ServerOpPlan) map[int]PlanStack {
	out := map[int]PlanStack{}
	for _, w := range p.Workers {
		for _, s := range w.Stacks {
			out[s.StackID] = s
		}
	}
	return out
}

func targetOf(s PlanStack) int {
	if s.MoveTarget == nil {
		return 0
	}
	return s.MoveTarget.WorkerID
}

func moveTargetByID(p ServerOpPlan, id int) PlanMoveTarget {
	for _, t := range p.MoveTargets {
		if t.WorkerID == id {
			return t
		}
	}
	return PlanMoveTarget{}
}

func TestEstimateStackMemory(t *testing.T) {
	stats := fp(700.2)
	cases := []struct {
		name    string
		compose string
		stats   *float64
		want    int
		source  string
	}{
		{"deploy limit", "services:\n  a:\n    image: x\n    deploy:\n      resources:\n        limits:\n          memory: 1.5g\n", nil, 1536, MEM_SOURCE_LIMITS},
		{"mem_limit, summed", "services:\n  a:\n    mem_limit: 512m\n  b:\n    mem_limit: 256M\n", stats, 768, MEM_SOURCE_LIMITS},
		{"deploy wins over mem_limit", "services:\n  a:\n    mem_limit: 4g\n    deploy:\n      resources:\n        limits:\n          memory: 1g\n", nil, 1024, MEM_SOURCE_LIMITS},
		{"replicas multiply", "services:\n  a:\n    deploy:\n      replicas: 3\n      resources:\n        limits:\n          memory: 256MiB\n", nil, 768, MEM_SOURCE_LIMITS},
		{"bytes", "services:\n  a:\n    mem_limit: 1073741824\n", nil, 1024, MEM_SOURCE_LIMITS},
		{"kilobytes round up", "services:\n  a:\n    mem_limit: 1500k\n", nil, 2, MEM_SOURCE_LIMITS},
		{"a service without a limit: stats", "services:\n  a:\n    mem_limit: 512m\n  b:\n    image: x\n", stats, 701, MEM_SOURCE_STATS},
		{"no limits, no stats: default", "services:\n  a:\n    image: x\n", nil, DefaultStackMemoryMB, MEM_SOURCE_DEFAULT},
		{"zero stats: default", "services:\n  a:\n    image: x\n", fp(0), DefaultStackMemoryMB, MEM_SOURCE_DEFAULT},
		{"bad unit: stats", "services:\n  a:\n    mem_limit: lots\n", stats, 701, MEM_SOURCE_STATS},
		{"does not parse: default", "services: [", nil, DefaultStackMemoryMB, MEM_SOURCE_DEFAULT},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, src := EstimateStackMemoryMB(sp(tc.compose), tc.stats)
			if got != tc.want || src != tc.source {
				t.Errorf("got %d (%s), want %d (%s)", got, src, tc.want, tc.source)
			}
		})
	}
	if got, src := EstimateStackMemoryMB(nil, nil); got != DefaultStackMemoryMB || src != MEM_SOURCE_DEFAULT {
		t.Errorf("no compose: %d %s", got, src)
	}
}

// spreadFixture is Sterling's shape (APL-1389): twelve 1 GB stacks on an
// affected worker and three targets, the roomiest with 6.5 GB.
func spreadFixture() ServerOpPlanInput {
	in := planFixture()
	in.MoveStateless = true
	in.Workers = append(in.Workers, PlanInputWorker{ID: 500, Name: "w5", ServerID: ip(5), Active: true, Connected: true})
	for i := range in.Workers {
		switch in.Workers[i].ID {
		case 200:
			in.Workers[i].FreeMemoryMB = fp(4096)
		case 300:
			in.Workers[i].FreeMemoryMB = fp(6656)
		case 500:
			in.Workers[i].FreeMemoryMB = fp(4096)
		}
	}
	for id := 1; id <= 12; id++ {
		in.Stacks[100] = append(in.Stacks[100], limStack(id, fmt.Sprint("s", id), 1024))
	}
	return in
}

func TestAssignMovesSpreadsAcrossTargets(t *testing.T) {
	p := BuildServerOpPlan(spreadFixture())
	if !p.Ready {
		t.Fatalf("twelve 1 GB stacks fit 14.5 GB: %v", p.Blockers)
	}
	count := map[int]int{}
	for _, s := range stacksByID(p) {
		if !s.WillMove || s.MemoryEstimateMB != 1024 || s.MemoryEstimateSource != MEM_SOURCE_LIMITS {
			t.Fatalf("stack %+v", s)
		}
		count[targetOf(s)]++
	}
	if count[300] != 6 || count[200] != 3 || count[500] != 3 {
		t.Errorf("spread %v, want w3 6, w2 3, w5 3", count)
	}
	// Each assignment is subtracted from the target's free memory.
	st := stacksByID(p)
	if r := st[1].MoveTarget.RemainingFreeMB; r == nil || *r != 5632 {
		t.Errorf("s1 leaves 5632 MB on w3: %v", r)
	}
	if targetOf(st[4]) != 200 || targetOf(st[5]) != 500 {
		t.Errorf("once w3 has less left, the others take stacks (tie: lowest id): s4 %d s5 %d", targetOf(st[4]), targetOf(st[5]))
	}
	want := map[int][2]float64{200: {3072, 1024}, 300: {6144, 512}, 500: {3072, 1024}}
	if len(p.MoveTargets) != 3 {
		t.Fatalf("move targets %+v", p.MoveTargets)
	}
	for _, mt := range p.MoveTargets {
		w := want[mt.WorkerID]
		if mt.AssignedMB != w[0] || mt.RemainingFreeMB == nil || *mt.RemainingFreeMB != w[1] || len(mt.Stacks) != int(w[0]/1024) || mt.ReservedMB != 0 {
			t.Errorf("target %d: %+v (remaining %v), want assigned %v remaining %v", mt.WorkerID, mt, mt.RemainingFreeMB, w[0], w[1])
		}
	}
	moves := PlannedMoves(p)
	if len(moves) != 12 {
		t.Errorf("the run moves all twelve: %d", len(moves))
	}
}

func TestAssignMovesLargestFirst(t *testing.T) {
	in := moveFixture()
	in.MoveStateless = true
	in.Workers[2].FreeMemoryMB, in.Workers[3].FreeMemoryMB = fp(3000), fp(5000) // w2, w3
	in.Stacks[100] = []structs.Stack{limStack(1, "small", 3000), limStack(2, "big", 5000)}
	p := BuildServerOpPlan(in)
	st := stacksByID(p)
	// In stack order small would take w3 and big would fit nowhere.
	if !p.Ready || targetOf(st[2]) != 300 || targetOf(st[1]) != 200 {
		t.Errorf("big first onto w3, small onto w2: big %d small %d blockers %v", targetOf(st[2]), targetOf(st[1]), p.Blockers)
	}
	if r := st[2].MoveTarget.RemainingFreeMB; r == nil || *r != 0 {
		t.Errorf("an exact fit fits: %v", r)
	}
}

func TestAssignMovesTies(t *testing.T) {
	in := moveFixture()
	in.MoveStateless = true
	in.Workers[2].FreeMemoryMB, in.Workers[3].FreeMemoryMB = fp(4096), fp(4096)
	in.Stacks[100] = []structs.Stack{limStack(7, "seven", 1024), limStack(3, "three", 1024)}
	p := BuildServerOpPlan(in)
	st := stacksByID(p)
	// Equal estimates: the lower stack id goes first, onto the lower worker
	// id of two equally free targets; then the other target has more left.
	if targetOf(st[3]) != 200 || targetOf(st[7]) != 300 {
		t.Errorf("three -> w2, seven -> w3; got %d and %d", targetOf(st[3]), targetOf(st[7]))
	}
	// Stable across runs: the same input, the same assignments.
	for range 20 {
		if q := stacksByID(BuildServerOpPlan(in)); targetOf(q[3]) != 200 || targetOf(q[7]) != 300 {
			t.Fatal("assignment is not deterministic")
		}
	}
}

func TestAssignMovesNoFit(t *testing.T) {
	t.Run("too big for any target", func(t *testing.T) {
		in := moveFixture()
		in.MoveStateless = true
		in.Stacks[100] = []structs.Stack{limStack(1, "huge", 9000)}
		p := BuildServerOpPlan(in)
		want := "no worker on another server has 9000 MB free (the most is 8192 MB on w3)"
		if p.Ready || len(p.Blockers) != 1 || !strings.Contains(p.Blockers[0], want) || !strings.Contains(p.Blockers[0], "stack huge is on worker vm10 and can't be moved automatically") {
			t.Fatalf("blockers %v, want one with %q", p.Blockers, want)
		}
		if s := stacksByID(p)[1]; s.Movable || s.WillMove || s.MoveTarget != nil {
			t.Errorf("a stack that fits nowhere does not move: %+v", s)
		}
		if mt := moveTargetByID(p, 300); mt.AssignedMB != 0 || *mt.RemainingFreeMB != 8192 {
			t.Errorf("nothing assigned to w3: %+v", mt)
		}
	})
	t.Run("the room runs out", func(t *testing.T) {
		in := moveFixture()
		in.MoveStateless = true
		in.Stacks[100] = []structs.Stack{limStack(1, "a", 5000), limStack(2, "b", 5000)}
		p := BuildServerOpPlan(in)
		st := stacksByID(p)
		if targetOf(st[1]) != 300 || st[2].WillMove {
			t.Fatalf("a takes w3, b fits nowhere: %+v %+v", st[1], st[2])
		}
		if want := "no worker on another server has 5000 MB free (the most is 3192 MB on w3)"; len(p.Blockers) != 1 || !strings.Contains(p.Blockers[0], want) {
			t.Errorf("blockers %v, want %q", p.Blockers, want)
		}
	})
	t.Run("placement narrows the room", func(t *testing.T) {
		in := moveFixture()
		in.MoveStateless = true
		in.Stacks[100] = []structs.Stack{{ID: 3, Name: "zoned", PlacementConstraints: sp(`{"zone":"a"}`),
			ComposeYAML: sp("services:\n  app:\n    mem_limit: 3g\n")}}
		p := BuildServerOpPlan(in)
		if want := "no worker on another server has 3072 MB free (the most is 2048 MB on w2)"; p.Ready || !strings.Contains(strings.Join(p.Blockers, "|"), want) {
			t.Errorf("w3 has room but not the label: %v", p.Blockers)
		}
	})
	t.Run("no target reports memory", func(t *testing.T) {
		in := moveFixture()
		in.MoveStateless = true
		in.Workers[2].FreeMemoryMB, in.Workers[3].FreeMemoryMB = nil, nil
		p := BuildServerOpPlan(in)
		if p.Ready || len(p.Blockers) != 2 || !strings.Contains(p.Blockers[0], NoMemoryReason) {
			t.Errorf("blockers %v", p.Blockers)
		}
	})
}

func TestAssignMovesHonoursConstraintsAndRolling(t *testing.T) {
	in := moveFixture()
	in.MoveStateless = true
	in.Workers[2].FreeMemoryMB = fp(1024) // w2
	in.Stacks[100] = []structs.Stack{limStack(1, "web", 512), {ID: 3, Name: "pinned", PlacementConstraints: sp(`{"zone":"a"}`),
		ComposeYAML: sp("services:\n  app:\n    mem_limit: 1g\n")}}
	st := stacksByID(BuildServerOpPlan(in))
	if targetOf(st[3]) != 200 || targetOf(st[1]) != 300 {
		t.Errorf("the zone-a stack takes w2 (its only target), web w3: %d %d", targetOf(st[3]), targetOf(st[1]))
	}

	// A target on a server of the same rolling run is never used, however
	// much room it has; a worker with no memory report is skipped.
	in.RollingSet = map[int]bool{3: true}
	in.Workers[2].FreeMemoryMB = fp(4096)
	in.Workers = append(in.Workers, PlanInputWorker{ID: 600, Name: "w6", ServerID: ip(6), Active: true, Connected: true})
	p := BuildServerOpPlan(in)
	st = stacksByID(p)
	if targetOf(st[1]) != 200 || targetOf(st[3]) != 200 || !p.Ready {
		t.Errorf("both go to w2: %d %d %v", targetOf(st[1]), targetOf(st[3]), p.Blockers)
	}
	for _, mt := range p.MoveTargets {
		if mt.WorkerID == 300 {
			t.Errorf("a rolling-run target is not a move target: %+v", p.MoveTargets)
		}
		if mt.WorkerID == 600 && (mt.RemainingFreeMB != nil || mt.AssignedMB != 0) {
			t.Errorf("w6 reports no memory: %+v", mt)
		}
	}
}

func TestAssignMovesPinnedAndReserved(t *testing.T) {
	in := moveFixture()
	in.MoveStateless = true
	// A run pins the stored plan's choice even when w3 now has more room.
	in.Pinned = map[int]int{1: 200}
	st := stacksByID(BuildServerOpPlan(in))
	if targetOf(st[1]) != 200 {
		t.Errorf("web stays pinned to w2: %d", targetOf(st[1]))
	}
	// A pin to a worker that is no longer a target falls back to the
	// greedy choice.
	in.Pinned = map[int]int{1: 400}
	if st = stacksByID(BuildServerOpPlan(in)); targetOf(st[1]) != 300 {
		t.Errorf("an invalid pin is ignored: %d", targetOf(st[1]))
	}
	// Memory an earlier server of the rolling plan reserves counts.
	in.Pinned = nil
	in.Reserved = map[int]float64{300: 8000}
	p := BuildServerOpPlan(in)
	if st = stacksByID(p); targetOf(st[1]) != 200 {
		t.Errorf("w3 has 192 MB left after the reservation: %d", targetOf(st[1]))
	}
	if mt := moveTargetByID(p, 300); mt.ReservedMB != 8000 || *mt.RemainingFreeMB != 192 {
		t.Errorf("w3: %+v", mt)
	}
}

func TestPlanSequenceReservesAcrossServers(t *testing.T) {
	ops := &ServerOps{}
	var seen []PlanOptions
	ops.plan = func(kind string, srv *structs.Server, o PlanOptions) (ServerOpPlan, error) {
		seen = append(seen, o)
		in := moveFixture()
		in.Server.ID, in.Server.Name = srv.ID, srv.Name
		in.Stacks[100] = []structs.Stack{limStack(1, "web", 6000)}
		o.Apply(&in)
		return BuildServerOpPlan(in), nil
	}
	plans, err := ops.PlanSequence(OP_PATCH, []*structs.Server{{ID: 1, Name: "a"}, {ID: 9, Name: "b"}}, true, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 || !seen[0].Rolling[9] || !seen[1].Rolling[1] || seen[1].Reserved[300] != 6000 {
		t.Fatalf("options %+v", seen)
	}
	// The first server's stack takes 6000 MB of w3: the second's doesn't fit.
	if !plans[0].Ready || plans[1].Ready || !strings.Contains(strings.Join(plans[1].Blockers, "|"), "the most is 2192 MB on w3") {
		t.Errorf("plans: %v / %v", plans[0].Blockers, plans[1].Blockers)
	}
}

// APL-1388: what stays on the server is listed as downtime; it blocks
// unless the plan accepts stateful downtime.
func TestPlanAcceptStatefulDowntime(t *testing.T) {
	base := func() ServerOpPlanInput {
		in := moveFixture()
		in.MoveStateless = true
		in.Stacks[100] = append(in.Stacks[100], structs.Stack{ID: 2, Name: "db",
			ComposeYAML: sp("services:\n  db:\n    image: postgres\n    volumes: [data:/var/lib]\nvolumes:\n  data: {}\n")})
		in.Databases[101] = []string{"SNSDB"}
		return in
	}
	p := BuildServerOpPlan(base())
	if p.Ready || len(p.Blockers) != 2 || !p.RequiresDowntimeAck || p.AcceptStatefulDowntime || len(p.Downtime) != 2 {
		t.Fatalf("without the flag both block and are listed: ready=%v blockers=%v downtime=%+v", p.Ready, p.Blockers, p.Downtime)
	}

	in := base()
	in.AcceptStatefulDowntime = true
	p = BuildServerOpPlan(in)
	if !p.Ready || len(p.Blockers) != 0 || !p.RequiresDowntimeAck || !p.AcceptStatefulDowntime {
		t.Fatalf("with the flag they don't block: ready=%v blockers=%v", p.Ready, p.Blockers)
	}
	if len(p.Downtime) != 2 {
		t.Fatalf("downtime %+v", p.Downtime)
	}
	st, db := p.Downtime[0], p.Downtime[1]
	if st.Kind != DOWNTIME_STACK || st.Name != "db" || st.StackID == nil || *st.StackID != 2 || st.WorkerID != 100 || st.Worker != "vm10" || !strings.Contains(st.Why, "named volumes: data") {
		t.Errorf("stack downtime %+v", st)
	}
	if db.Kind != DOWNTIME_DATABASE || db.Name != "SNSDB" || db.StackID != nil || db.WorkerID != 101 || db.Worker != "bare" || db.Why == "" {
		t.Errorf("database downtime %+v", db)
	}
	if len(PlannedMoves(p)) != 2 {
		t.Errorf("the movable stacks still move: %+v", PlannedMoves(p))
	}

	// Without move_stateless every stack stays: all are downtime.
	in.MoveStateless = false
	p = BuildServerOpPlan(in)
	if !p.Ready || len(p.Downtime) != 4 || len(PlannedMoves(p)) != 0 || !strings.Contains(p.Downtime[0].Why, "move_stateless is off") {
		t.Errorf("ready=%v downtime=%+v", p.Ready, p.Downtime)
	}

	// Other blockers are untouched by the flag.
	in.Connected = false
	if p = BuildServerOpPlan(in); p.Ready || len(p.Blockers) != 1 {
		t.Errorf("a disconnected server still blocks: %v", p.Blockers)
	}

	// A drained server has nothing to accept.
	clean := planFixture()
	clean.AcceptStatefulDowntime = true
	if p = BuildServerOpPlan(clean); p.RequiresDowntimeAck || len(p.Downtime) != 0 || !p.Ready {
		t.Errorf("drained: %+v", p.Downtime)
	}
}

func TestDowntimeRefusal(t *testing.T) {
	id := 2
	planned := ServerOpPlan{AcceptStatefulDowntime: true, Downtime: []PlanDowntime{
		{Kind: DOWNTIME_STACK, Name: "db", StackID: &id, WorkerID: 100, Worker: "vm10"},
		{Kind: DOWNTIME_DATABASE, Name: "SNSDB", WorkerID: 101, Worker: "bare"}}}
	fresh := planned
	if msg := DowntimeRefusal(planned, fresh); msg != "" {
		t.Errorf("the same downtime runs: %s", msg)
	}
	fresh.Downtime = planned.Downtime[:1]
	if msg := DowntimeRefusal(planned, fresh); msg != "" {
		t.Errorf("less downtime runs: %s", msg)
	}
	fresh.Downtime = append(append([]PlanDowntime{}, planned.Downtime...), PlanDowntime{Kind: DOWNTIME_DATABASE, Name: "GEODB", WorkerID: 101, Worker: "bare"})
	if msg := DowntimeRefusal(planned, fresh); !strings.Contains(msg, "database GEODB on worker bare") || !strings.Contains(msg, "plan again") {
		t.Errorf("new downtime refuses: %q", msg)
	}
	// The same database on another worker is new too.
	fresh.Downtime = []PlanDowntime{{Kind: DOWNTIME_DATABASE, Name: "SNSDB", WorkerID: 100, Worker: "vm10"}}
	if DowntimeRefusal(planned, fresh) == "" {
		t.Error("a database on another worker is not the accepted one")
	}
	fresh.AcceptStatefulDowntime = false
	if DowntimeRefusal(planned, fresh) != "" {
		t.Error("without the flag downtime blocks as blockers instead")
	}
}

func TestPlanMismatch(t *testing.T) {
	o := query.ServerOperation{ID: 7, PlanID: "p", ServerID: 1}
	if PlanMismatch(o, false) != nil {
		t.Error("matching (false) runs")
	}
	ve := PlanMismatch(o, true)
	if ve == nil || ve.Status != 409 || ve.Code != ErrCodeServerPlanMismatch || ve.Data.(map[string]any)["code"] != "plan_mismatch" {
		t.Fatalf("adding the flag at run time: %+v", ve)
	}
	o.AcceptStatefulDowntime = true
	if PlanMismatch(o, true) != nil {
		t.Error("matching (true) runs")
	}
	if ve = PlanMismatch(o, false); ve == nil || ve.Code != 4116 {
		t.Errorf("dropping the flag at run time: %+v", ve)
	}
}

// The JSON names lattice-web and the MCP read (APL-1388/1389).
func TestPlanJSONNames(t *testing.T) {
	in := moveFixture()
	in.MoveStateless, in.AcceptStatefulDowntime = true, true
	in.Databases[101] = []string{"SNSDB"}
	b, err := json.Marshal(BuildServerOpPlan(in))
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{`"accept_stateful_downtime":true`, `"requires_downtime_ack":true`, `"downtime":[{"kind":"database","name":"SNSDB","worker_id":101,"worker":"bare","why":`,
		`"memory_estimate_mb":512`, `"memory_estimate_source":"default"`, `"remaining_free_mb":7680`, `"move_targets":[{"worker_id":200,"worker_name":"w2","server_id":2,"free_memory_mb":2048,"reserved_mb":0,"assigned_mb":512,"remaining_free_mb":1536,"stacks":["pinned"]}`} {
		if !strings.Contains(string(b), k) {
			t.Errorf("plan JSON lacks %s:\n%s", k, b)
		}
	}
}
