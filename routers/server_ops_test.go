package routers

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aidenappl/lattice-api/socket"
	"github.com/aidenappl/lattice-api/structs"
)

// planFixture: server 1 runs VM 10 (worker 100, online); worker 101 is bound
// to the server directly; workers 200 (server 2) and 300 (server 3) are
// elsewhere; one unmanaged VM is running.
func planFixture() ServerOpPlanInput {
	mods, _ := json.Marshal([]string{"hyperv", "windows.updates", "windows.reboot", "windows.licence"})
	return ServerOpPlanInput{
		Kind:      OP_PATCH,
		Server:    structs.Server{ID: 1, Name: "sterling", WritableModules: mods},
		Connected: true,
		Pending: []structs.ServerUpdate{{UpdateID: "kb1", Title: sp("Cumulative"), State: structs.UPDATE_STATE_PENDING},
			{UpdateID: "kb2", Title: sp("Defender"), State: structs.UPDATE_STATE_PENDING}},
		Observed: []structs.ServerVM{
			{HVID: "a", Name: "lattice-vm-10", State: sp("Running"), LatticeVMID: ip(10), Managed: true},
			{HVID: "b", Name: "dc01", State: sp("Running")},
			{HVID: "c", Name: "old", State: sp("Off")},
		},
		LatticeVMs: []structs.VM{{ID: 10, Name: "lattice-vm-10", Status: structs.VM_ONLINE, WorkerID: ip(100)}},
		Workers: []PlanInputWorker{
			{ID: 100, Name: "vm10", ServerID: ip(1), Active: true, Connected: true},
			{ID: 101, Name: "bare", ServerID: ip(1), Active: true, Connected: true},
			{ID: 200, Name: "w2", ServerID: ip(2), Active: true, Connected: true, Labels: map[string]string{"zone": "a"}},
			{ID: 300, Name: "w3", ServerID: ip(3), Active: true, Connected: true},
			{ID: 400, Name: "offline", Active: true, Connected: false},
		},
		BoundWorkers: []int{100, 101},
		Stacks:       map[int][]structs.Stack{},
		Databases:    map[int][]string{},
	}
}

func TestPlanReadyWhenDrained(t *testing.T) {
	p := BuildServerOpPlan(planFixture())
	if !p.Ready {
		t.Fatalf("a drained server is ready (ack is checked separately): %+v", p.Blockers)
	}
	if !p.RequiresAck || len(p.Blockers) != 0 {
		t.Fatalf("want ack only, got ack=%v blockers=%v", p.RequiresAck, p.Blockers)
	}
	if len(p.UnmanagedVMs) != 2 || !p.UnmanagedVMs[0].Running || p.UnmanagedVMs[1].Running {
		t.Errorf("unmanaged vms: %+v", p.UnmanagedVMs)
	}
	if len(p.ManagedVMs) != 1 || !p.ManagedVMs[0].Running {
		t.Errorf("managed vms: %+v", p.ManagedVMs)
	}
	if len(p.Workers) != 2 || p.Workers[0].WorkerID != 100 || p.Workers[0].VMID == nil || p.Workers[1].VMID != nil {
		t.Errorf("workers: %+v", p.Workers)
	}
	if len(p.Updates) != 2 || !p.RebootRequired {
		t.Errorf("updates: %+v", p.Updates)
	}
	e := p.EstimatedDowntime
	if e.TotalS != e.VMShutdownS+e.InstallS+e.RebootS+e.VMStartS || e.VMShutdownS == 0 || e.InstallS != estInstallBaseS+2*estInstallPerUpdS {
		t.Errorf("estimate: %+v", e)
	}
	if RunRefusal(p, false) == "" || RunRefusal(p, true) != "" {
		t.Errorf("RunRefusal: without ack %q, with ack %q", RunRefusal(p, false), RunRefusal(p, true))
	}
}

func TestPlanRefusesWhileStacksOrDatabasesRemain(t *testing.T) {
	in := planFixture()
	in.Stacks[100] = []structs.Stack{
		{ID: 1, Name: "web", ComposeYAML: sp("services:\n  web:\n    image: nginx\n")},
		{ID: 2, Name: "db", ComposeYAML: sp("services:\n  db:\n    image: postgres\n    volumes: [data:/var/lib]\nvolumes:\n  data: {}\n")},
		{ID: 3, Name: "pinned", PlacementConstraints: sp(`{"zone":"a"}`)},
		{ID: 4, Name: "nowhere", PlacementConstraints: sp(`{"zone":"z"}`)},
	}
	in.Databases[101] = []string{"pg-main"}
	p := BuildServerOpPlan(in)
	if p.Ready || RunRefusal(p, true) == "" {
		t.Fatal("a plan with stacks left on affected workers must not be ready")
	}
	if len(p.Blockers) != 5 {
		t.Errorf("want 4 stack + 1 database blockers, got %v", p.Blockers)
	}
	st := map[string]PlanStack{}
	for _, s := range p.Workers[0].Stacks {
		st[s.Name] = s
	}
	if !st["web"].Movable || len(st["web"].Targets) != 2 {
		t.Errorf("web should be movable to w2 and w3 (not the offline worker or this server's): %+v", st["web"])
	}
	if st["db"].Movable || !slices.Contains(st["db"].Reasons, "named volumes: data") {
		t.Errorf("db has volumes: %+v", st["db"])
	}
	if !st["pinned"].Movable || len(st["pinned"].Targets) != 1 || st["pinned"].Targets[0].WorkerID != 200 {
		t.Errorf("pinned should only fit w2: %+v", st["pinned"])
	}
	if st["nowhere"].Movable || len(st["nowhere"].Targets) != 0 {
		t.Errorf("nowhere has no target: %+v", st["nowhere"])
	}
	if !slices.Equal(p.Workers[1].Databases, []string{"pg-main"}) {
		t.Errorf("databases: %+v", p.Workers[1])
	}
}

func TestPlanRollingFlagsTargetsInTheSameRun(t *testing.T) {
	in := planFixture()
	in.Stacks[101] = []structs.Stack{{ID: 1, Name: "pinned", PlacementConstraints: sp(`{"zone":"a"}`)}, {ID: 2, Name: "free"}}
	in.RollingSet = map[int]bool{2: true}
	p := BuildServerOpPlan(in)
	st := p.Workers[1].Stacks
	if !st[0].OnlyTargetsInRollingSet || st[0].Movable || !st[0].Targets[0].InRollingSet {
		t.Errorf("pinned's only target (server 2) is in the run: %+v", st[0])
	}
	if st[1].OnlyTargetsInRollingSet || !st[1].Movable {
		t.Errorf("free can go to server 3: %+v", st[1])
	}
}

func TestPlanBlockers(t *testing.T) {
	cases := map[string]func(*ServerOpPlanInput){
		"not connected":      func(in *ServerOpPlanInput) { in.Connected = false },
		"windows.updates":    func(in *ServerOpPlanInput) { in.Server.WritableModules = json.RawMessage(`["windows.reboot"]`) },
		"no pending updates": func(in *ServerOpPlanInput) { in.Pending = nil },
		"not an evaluation":  func(in *ServerOpPlanInput) { in.Kind = OP_REARM; in.Licence = &socket.HostLicence{Name: "Datacenter"} },
		"no rearms left": func(in *ServerOpPlanInput) {
			in.Kind = OP_REARM
			in.Licence = &socket.HostLicence{Name: "Eval", Eval: true, RearmsRemaining: ip(0)}
		},
		"not reported its lic": func(in *ServerOpPlanInput) { in.Kind = OP_REARM },
	}
	for want, mut := range cases {
		in := planFixture()
		mut(&in)
		p := BuildServerOpPlan(in)
		if !strings.Contains(strings.Join(p.Blockers, "|"), want) {
			t.Errorf("%s: blockers %v", want, p.Blockers)
		}
	}
	in := planFixture()
	in.Kind = OP_REARM
	in.Licence = &socket.HostLicence{Name: "Eval", Eval: true, RearmsRemaining: ip(3)}
	if p := BuildServerOpPlan(in); len(p.Blockers) != 0 || len(p.Updates) != 0 {
		t.Errorf("a rearm needs no updates: %v", p.Blockers)
	}
}

func TestOpStepsAndOutcomes(t *testing.T) {
	want := []string{"maintenance_on", "drain_check", "vm_shutdown", "updates_install", "host_reboot", "host_return",
		"vm_start", "verify", "maintenance_off"}
	if got := OpSteps(OP_PATCH); !slices.Equal(got, want) {
		t.Errorf("patch steps %v", got)
	}
	if got := OpSteps(OP_REARM); got[3] != "licence_rearm" || len(got) != len(want) {
		t.Errorf("rearm steps %v", got)
	}
	// The drain is checked before any VM goes down, maintenance is on
	// before either, and it only goes off last.
	steps := OpSteps(OP_PATCH)
	if slices.Index(steps, STEP_DRAIN_CHECK) > slices.Index(steps, STEP_VM_SHUTDOWN) ||
		slices.Index(steps, STEP_MAINTENANCE_ON) != 0 || steps[len(steps)-1] != STEP_MAINTENANCE_OFF {
		t.Errorf("step order %v", steps)
	}
	for _, tc := range []struct {
		step     string
		status   string
		maintOff bool
		restart  bool
		priority string
	}{
		{STEP_DRAIN_CHECK, OPS_BLOCKED, true, false, "P3"},
		{STEP_VM_SHUTDOWN, OPS_FAILED, false, true, "P2"},
		{STEP_UPDATES_INSTALL, OPS_FAILED, false, true, "P2"},
		{STEP_HOST_REBOOT, OPS_FAILED, false, true, "P2"},
		{STEP_HOST_RETURN, OPS_UNREACHABLE, false, false, "P1"},
		{STEP_VM_START, OPS_VMS_NOT_BACK, false, false, "P1"},
		{STEP_VERIFY, OPS_VERIFY, true, false, "P2"},
	} {
		o := FailureOutcome(tc.step)
		if o.Status != tc.status || o.MaintenanceOff != tc.maintOff || o.RestartVMs != tc.restart || o.Priority != tc.priority {
			t.Errorf("%s: %+v", tc.step, o)
		}
	}
}

func TestRearmVerified(t *testing.T) {
	t0 := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	t1 := t0.Add(180 * 24 * time.Hour)
	before := &socket.HostLicence{ExpiresAt: &t0}
	if RearmVerified(before, &socket.HostLicence{ExpiresAt: &t1}) != "" {
		t.Error("a later expiry verifies")
	}
	if RearmVerified(before, &socket.HostLicence{ExpiresAt: &t0}) == "" {
		t.Error("the same expiry does not verify")
	}
	if RearmVerified(before, &socket.HostLicence{}) == "" {
		t.Error("no expiry does not verify")
	}
}

func TestOpJobRouting(t *testing.T) {
	s := &ServerOps{}
	if s.OnJobStatus(socket.HostJobStatus{JobID: "vm-1-create-ab"}) {
		t.Error("vm jobs are not operation jobs")
	}
	id := newOpJobID(7, "install")
	ch := make(chan socket.HostJobStatus, 1)
	s.jobs = map[string]chan socket.HostJobStatus{id: ch}
	if !s.OnJobStatus(socket.HostJobStatus{JobID: id, Status: "running"}) || len(ch) != 0 {
		t.Error("running is not delivered")
	}
	if !s.OnJobStatus(socket.HostJobStatus{JobID: id, Status: "succeeded"}) || len(ch) != 1 {
		t.Error("succeeded is delivered")
	}
}

func TestInstallResult(t *testing.T) {
	s := &ServerOps{}
	r := &opRun{report: map[string]any{}}
	if _, err := s.installResult(r, socket.HostJobStatus{Status: "failed", Error: socket.HostErrNothingToApply}, nil); err != nil || !r.noBoot {
		t.Errorf("nothing_to_install skips the reboot: %v %v", err, r.noBoot)
	}
	r = &opRun{report: map[string]any{}}
	if _, err := s.installResult(r, socket.HostJobStatus{Status: "failed", Error: "0x80240022"}, nil); err == nil || r.noBoot {
		t.Error("a failed install fails the step")
	}
}

func TestConfirmAndDestroyReason(t *testing.T) {
	if !ConfirmMatches([]string{"a", "b"}, []string{"a", " b "}) || ConfirmMatches([]string{"a", "b"}, []string{"b", "a"}) ||
		ConfirmMatches([]string{"a"}, nil) {
		t.Error("ConfirmMatches")
	}
	if destroyReasonError(VMActor{IsToken: true}, "") == "" || destroyReasonError(VMActor{IsToken: true}, "done") != "" ||
		destroyReasonError(VMActor{}, "") != "" || destroyReasonError(VMActor{}, strings.Repeat("x", 513)) == "" {
		t.Error("destroyReasonError")
	}
}
