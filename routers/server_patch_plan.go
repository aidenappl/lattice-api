package routers

import (
	"encoding/json"
	"sort"
	"strings"

	"github.com/aidenappl/lattice-api/socket"
	"github.com/aidenappl/lattice-api/structs"
)

// Server patch / licence rearm planning (APL-931). Pure: BuildServerOpPlan
// is table-tested. The plan says where each affected stack could go. By
// default the run is refused while any affected worker still holds a stack or
// a managed database (the operator moves them first). With move_stateless the
// run moves each movable stack to its chosen target (move_target) before
// maintenance, and only the stacks it can't move (and managed databases)
// still block. Targets are load-aware (APL-1389, move_assign.go). What stays
// is listed in downtime; with accept_stateful_downtime (APL-1388) it goes
// down with the server instead of blocking.

// Operation kinds.
const (
	OP_PATCH = "patch"
	OP_REARM = "rearm"
)

// PlanUpdate is one Windows update the run installs.
type PlanUpdate struct {
	ID             string  `json:"id"`
	Title          string  `json:"title"`
	Classification string  `json:"classification"`
	Severity       *string `json:"severity"`
	SizeBytes      int64   `json:"size_bytes"`
	RebootRequired bool    `json:"reboot_required"`
}

// PlanTarget is a worker a stack could move to.
type PlanTarget struct {
	WorkerID   int    `json:"worker_id"`
	WorkerName string `json:"worker_name"`
	ServerID   *int   `json:"server_id"`
	// InRollingSet: the target's server is also in this rolling run.
	InRollingSet bool `json:"in_rolling_set,omitempty"`
	// FreeMemoryMB is the worker's last reported free memory (nil: none).
	FreeMemoryMB *float64 `json:"free_memory_mb,omitempty"`
	// RemainingFreeMB (move_target only) is the free memory left on it
	// after this stack and the ones the plan assigned before it (APL-1389).
	RemainingFreeMB *float64 `json:"remaining_free_mb,omitempty"`
}

// PlanStack is an active stack on an affected worker.
type PlanStack struct {
	StackID  int          `json:"stack_id"`
	Name     string       `json:"name"`
	WorkerID int          `json:"worker_id"`
	Movable  bool         `json:"movable"`
	Reasons  []string     `json:"reasons,omitempty"`
	Targets  []PlanTarget `json:"targets"`
	// OnlyTargetsInRollingSet: every target sits on another server of the
	// same rolling run, so moving it there would put it down twice.
	OnlyTargetsInRollingSet bool `json:"only_targets_in_rolling_set,omitempty"`
	// WillMove: the plan asked for move_stateless and the stack is movable,
	// so the run moves it to MoveTarget before maintenance.
	WillMove   bool        `json:"will_move"`
	MoveTarget *PlanTarget `json:"move_target,omitempty"`
	// EphemeralVolumes are its named volumes recreated empty when it moves
	// (APL-1376: monitor spools, caches; see ClassifyStackVolumes).
	EphemeralVolumes []string `json:"ephemeral_volumes"`
	// MoveNote is EphemeralMoveNote when it will move with ephemeral
	// volumes.
	MoveNote string `json:"move_note,omitempty"`
	// MemoryEstimateMB is what the move plan counts it as (APL-1389), from
	// MemoryEstimateSource: limits, stats or default.
	MemoryEstimateMB     int    `json:"memory_estimate_mb"`
	MemoryEstimateSource string `json:"memory_estimate_source"`
}

// PlanWorker is a worker that goes down with the server.
type PlanWorker struct {
	WorkerID  int         `json:"worker_id"`
	Name      string      `json:"name"`
	Connected bool        `json:"connected"`
	VMID      *int        `json:"vm_id,omitempty"`
	Stacks    []PlanStack `json:"stacks"`
	Databases []string    `json:"databases"`
}

// PlanVM is a Lattice VM on the server.
type PlanVM struct {
	VMID     int    `json:"vm_id"`
	Name     string `json:"name"`
	Status   string `json:"status"`
	State    string `json:"state"` // as the host reports it
	Running  bool   `json:"running"`
	WorkerID *int   `json:"worker_id"`
	// Origin is created or adopted (APL-1369). Both are stopped and started
	// around the reboot, and their workers go down with the server.
	Origin string `json:"origin"`
}

// PlanUnmanagedVM is a VM Lattice does not manage: host_reboot does not
// consider it, so it goes down with the host. Running ones need ack.
type PlanUnmanagedVM struct {
	HVID    string `json:"hv_id"`
	Name    string `json:"name"`
	State   string `json:"state"`
	Running bool   `json:"running"`
}

// PlanEstimate is the downtime estimate, in seconds.
type PlanEstimate struct {
	VMShutdownS int `json:"vm_shutdown_s"`
	InstallS    int `json:"install_s"`
	RebootS     int `json:"reboot_s"`
	VMStartS    int `json:"vm_start_s"`
	TotalS      int `json:"total_s"`
}

// ServerOpPlan is what a run will do and what blocks it.
type ServerOpPlan struct {
	Kind          string `json:"kind"`
	MoveStateless bool   `json:"move_stateless"`
	// AcceptStatefulDowntime (APL-1388): Downtime goes down with the server
	// instead of blocking. A run must pass the same value.
	AcceptStatefulDowntime bool                `json:"accept_stateful_downtime"`
	ServerID               int                 `json:"server_id"`
	ServerName             string              `json:"server_name"`
	Updates                []PlanUpdate        `json:"updates"`
	RebootRequired         bool                `json:"reboot_required"`
	Licence                *socket.HostLicence `json:"licence,omitempty"`
	ManagedVMs             []PlanVM            `json:"managed_vms"`
	Workers                []PlanWorker        `json:"workers"`
	// GoingDownVMs names the adopted VMs with no worker (APL-1369): they
	// run something Lattice doesn't manage, which goes down with the server
	// (their workers, when bound, are in Workers instead).
	GoingDownVMs []string          `json:"going_down_vms"`
	UnmanagedVMs []PlanUnmanagedVM `json:"unmanaged_vms"`
	RequiresAck  bool              `json:"requires_unmanaged_ack"`
	Blockers     []string          `json:"blockers"`
	// MaintHelper is the server's maint_helper (APL-931; null: unknown);
	// missing is a blocker. Warnings do not block (an outdated helper).
	MaintHelper       *string      `json:"maint_helper"`
	Warnings          []string     `json:"warnings"`
	Ready             bool         `json:"ready"`
	EstimatedDowntime PlanEstimate `json:"estimated_downtime"`
	// MoveTargets is where a move_stateless plan sends its stacks, with the
	// memory it assigns each target (APL-1389).
	MoveTargets []PlanMoveTarget `json:"move_targets"`
	// Downtime is what stays on the server and goes down with it: stacks
	// that won't move and managed databases (APL-1388). Each also blocks
	// unless the plan accepts stateful downtime.
	Downtime            []PlanDowntime `json:"downtime"`
	RequiresDowntimeAck bool           `json:"requires_downtime_ack"`
}

// PlanInputWorker is a worker the planner knows about.
type PlanInputWorker struct {
	ID        int
	Name      string
	ServerID  *int
	Active    bool
	Connected bool
	Labels    map[string]string
	// FreeMemoryMB is the latest metrics sample's free memory (nil: none).
	FreeMemoryMB *float64
}

// ServerOpPlanInput is everything BuildServerOpPlan reads.
type ServerOpPlanInput struct {
	Kind         string
	Server       structs.Server
	Connected    bool
	Pending      []structs.ServerUpdate // state pending
	Licence      *socket.HostLicence
	Observed     []structs.ServerVM
	LatticeVMs   []structs.VM            // on this server, not destroyed
	Workers      []PlanInputWorker       // every active worker
	BoundWorkers []int                   // workers.server_id = this server
	Stacks       map[int][]structs.Stack // active stacks per worker
	Databases    map[int][]string        // active managed DBs per worker
	RollingSet   map[int]bool            // other servers in the same rolling run
	// MoveStateless: plan the moves a move_stateless run makes.
	MoveStateless bool
	// MoveBlockers are reasons outside the compose a stack can't move:
	// container or stack volume records, an operator stop (per stack id).
	MoveBlockers map[int][]string
	// RecordEphemeral are ephemeral volumes found in a stack's records
	// (container mounts, stack volume rows) beyond its compose (per stack id).
	RecordEphemeral map[int][]string
	// StackMemoryMB is a stack's recent container memory use (per stack id;
	// absent: no samples).
	StackMemoryMB map[int]float64
	// AcceptStatefulDowntime, Reserved and Pinned: see PlanOptions.
	AcceptStatefulDowntime bool
	Reserved               map[int]float64
	Pinned                 map[int]int
}

// Estimates (seconds). Rough by design: the plan shows them as estimates.
const (
	estVMShutdownS    = 180
	estInstallBaseS   = 300
	estInstallPerUpdS = 120
	estRearmS         = 60
	estRebootS        = 600
	estVMStartS       = 300
)

func stateRunning(state string) bool {
	s := strings.ToLower(state)
	return s != "" && s != "off" && s != "saved"
}

// StackMoveBlockers lists why a stack cannot simply be redeployed elsewhere
// (its data would stay behind). Ephemeral volumes don't block (APL-1376).
func StackMoveBlockers(compose *string) []string {
	return ClassifyStackVolumes(compose).Blockers
}

func placementOK(constraints *string, labels map[string]string) bool {
	if constraints == nil || *constraints == "" {
		return true
	}
	var c map[string]string
	if json.Unmarshal([]byte(*constraints), &c) != nil {
		return false
	}
	for k, v := range c {
		if labels[k] != v {
			return false
		}
	}
	return true
}

// planStack is one stack on an affected worker: its volumes, targets,
// movability and memory estimate. assignMoves picks its move target.
func planStack(in ServerOpPlanInput, st structs.Stack, workerID int, affected map[int]bool) PlanStack {
	ps := PlanStack{StackID: st.ID, Name: st.Name, WorkerID: workerID, Targets: []PlanTarget{}}
	vols := ClassifyStackVolumes(st.ComposeYAML)
	for _, name := range in.RecordEphemeral[st.ID] {
		vols.addEphemeral(name)
	}
	ps.EphemeralVolumes = append([]string{}, vols.Ephemeral...)
	ps.Reasons = append(vols.Blockers, in.MoveBlockers[st.ID]...)
	var stats *float64
	if mb, ok := in.StackMemoryMB[st.ID]; ok {
		stats = &mb
	}
	ps.MemoryEstimateMB, ps.MemoryEstimateSource = EstimateStackMemoryMB(st.ComposeYAML, stats)
	outside := 0
	for _, cand := range in.Workers {
		if affected[cand.ID] || !cand.Active || !cand.Connected || !placementOK(st.PlacementConstraints, cand.Labels) {
			continue
		}
		if cand.ServerID != nil && *cand.ServerID == in.Server.ID {
			continue
		}
		t := PlanTarget{WorkerID: cand.ID, WorkerName: cand.Name, ServerID: cand.ServerID, FreeMemoryMB: cand.FreeMemoryMB}
		if cand.ServerID != nil && in.RollingSet[*cand.ServerID] {
			t.InRollingSet = true
		} else {
			outside++
		}
		ps.Targets = append(ps.Targets, t)
	}
	if len(ps.Targets) == 0 {
		ps.Reasons = append(ps.Reasons, "no connected worker on another server satisfies its placement")
	} else if outside == 0 {
		ps.OnlyTargetsInRollingSet = true
		ps.Reasons = append(ps.Reasons, "its only targets are on servers in this rolling run")
	}
	ps.Movable = len(ps.Reasons) == 0
	return ps
}

// planStayers turns what stays on the affected workers (stacks that won't
// move, managed databases) into Downtime entries, and blockers unless the
// plan accepts stateful downtime (APL-1388).
func planStayers(p *ServerOpPlan, in ServerOpPlanInput) {
	stay := func(d PlanDowntime, blocker string) {
		p.Downtime = append(p.Downtime, d)
		if !in.AcceptStatefulDowntime {
			p.Blockers = append(p.Blockers, blocker)
		}
	}
	for wi := range p.Workers {
		pw := &p.Workers[wi]
		for si := range pw.Stacks {
			ps := &pw.Stacks[si]
			if ps.WillMove {
				// The run moves it before maintenance: not a blocker.
				if len(ps.EphemeralVolumes) > 0 {
					ps.MoveNote = EphemeralMoveNote
				}
				continue
			}
			id := ps.StackID
			d := PlanDowntime{Kind: DOWNTIME_STACK, Name: ps.Name, StackID: &id, WorkerID: pw.WorkerID, Worker: pw.Name, Why: strings.Join(ps.Reasons, "; ")}
			if in.MoveStateless {
				stay(d, "stack "+ps.Name+" is on worker "+pw.Name+" and can't be moved automatically ("+d.Why+"): move it by hand first")
				continue
			}
			if d.Why == "" {
				d.Why = "the plan does not move stacks (move_stateless is off)"
			}
			stay(d, "stack "+ps.Name+" is on worker "+pw.Name+": move it to a worker on another server first")
		}
		for _, db := range pw.Databases {
			stay(PlanDowntime{Kind: DOWNTIME_DATABASE, Name: db, WorkerID: pw.WorkerID, Worker: pw.Name, Why: "managed database: it goes down with the server"},
				"managed database "+db+" is on worker "+pw.Name+": it goes down with the server; move or stop it first")
		}
	}
	p.RequiresDowntimeAck = len(p.Downtime) > 0
}

// BuildServerOpPlan plans a patch or rearm of one server.
func BuildServerOpPlan(in ServerOpPlanInput) ServerOpPlan {
	p := ServerOpPlan{Kind: in.Kind, MoveStateless: in.MoveStateless, AcceptStatefulDowntime: in.AcceptStatefulDowntime, ServerID: in.Server.ID,
		ServerName: in.Server.Name, Licence: in.Licence, Updates: []PlanUpdate{}, ManagedVMs: []PlanVM{}, Workers: []PlanWorker{},
		GoingDownVMs: []string{}, UnmanagedVMs: []PlanUnmanagedVM{}, Blockers: []string{}, MaintHelper: in.Server.MaintHelper,
		Warnings: []string{}, MoveTargets: []PlanMoveTarget{}, Downtime: []PlanDowntime{}}
	block := func(msg string) { p.Blockers = append(p.Blockers, msg) }

	if !in.Connected {
		block("the server is not connected")
	}
	need := []string{socket.HostModuleWindowsReboot}
	if in.Kind == OP_PATCH {
		need = append(need, socket.HostModuleWindowsUpdates)
	} else {
		need = append(need, socket.HostModuleWindowsLicence)
	}
	var writable []string
	_ = json.Unmarshal(in.Server.WritableModules, &writable) // invalid JSON = none writable
	hasMod := map[string]bool{}
	for _, m := range writable {
		hasMod[m] = true
	}
	for _, m := range need {
		if !hasMod[m] {
			block(m + " is not in the server's writable_modules")
		}
	}
	// Every patch and rearm step on the host (updates_install,
	// licence_rearm, host_reboot) needs an administrator: an unelevated
	// agent without its SYSTEM helper would fail them after the workers
	// were drained (APL-931).
	if MaintHelperMissing(&in.Server) {
		block("the SYSTEM maintenance helper is missing (maint_helper_missing): " + MaintHelperInstallHint)
	} else if MaintHelperOutdated(&in.Server) {
		p.Warnings = append(p.Warnings, maintHelperOutdatedWarning(&in.Server))
	}

	switch in.Kind {
	case OP_PATCH:
		for _, u := range in.Pending {
			pu := PlanUpdate{ID: u.UpdateID, Title: derefStr(u.Title), Classification: derefStr(u.Classification),
				Severity: u.Severity, RebootRequired: u.RebootRequired}
			if u.SizeBytes != nil {
				pu.SizeBytes = *u.SizeBytes
			}
			p.Updates = append(p.Updates, pu)
		}
		if len(p.Updates) == 0 {
			block("no pending updates")
		}
		// Every patch run reboots: lattice-host never does, and most
		// cumulative updates need one.
		p.RebootRequired = true
	case OP_REARM:
		switch {
		case in.Licence == nil:
			block("the server has not reported its licence")
		case !in.Licence.Eval:
			block("the licence is not an evaluation")
		case in.Licence.RearmsRemaining != nil && *in.Licence.RearmsRemaining <= 0:
			block("no rearms left")
		}
		p.RebootRequired = true
	}

	observed := map[int]structs.ServerVM{}
	for _, o := range in.Observed {
		if o.LatticeVMID != nil {
			observed[*o.LatticeVMID] = o
		} else if !o.Managed {
			st := derefStr(o.State)
			p.UnmanagedVMs = append(p.UnmanagedVMs, PlanUnmanagedVM{HVID: o.HVID, Name: o.Name, State: st, Running: stateRunning(st)})
			if stateRunning(st) {
				p.RequiresAck = true
			}
		}
	}
	vmByWorker := map[int]int{}
	for _, v := range in.LatticeVMs {
		pv := PlanVM{VMID: v.ID, Name: v.Name, Status: v.Status, WorkerID: v.WorkerID, Origin: v.Origin}
		if pv.Origin == "" {
			pv.Origin = structs.VM_ORIGIN_CREATED
		}
		if o, ok := observed[v.ID]; ok {
			pv.State = derefStr(o.State)
			pv.Running = stateRunning(pv.State)
		}
		p.ManagedVMs = append(p.ManagedVMs, pv)
		// A worker on an adopted VM goes down like one on a created VM (and
		// move_stateless drains it the same way); an adopted VM with no
		// worker is named on its own.
		if v.WorkerID != nil {
			vmByWorker[*v.WorkerID] = v.ID
		} else if v.Adopted() {
			p.GoingDownVMs = append(p.GoingDownVMs, v.Name)
		}
	}

	sort.Strings(p.GoingDownVMs)

	workers := map[int]PlanInputWorker{}
	for _, w := range in.Workers {
		workers[w.ID] = w
	}
	affected := map[int]bool{}
	for _, id := range in.BoundWorkers {
		affected[id] = true
	}
	for id := range vmByWorker {
		affected[id] = true
	}
	ids := make([]int, 0, len(affected))
	for id := range affected {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	for _, id := range ids {
		w := workers[id]
		pw := PlanWorker{WorkerID: id, Name: w.Name, Connected: w.Connected, Stacks: []PlanStack{}, Databases: in.Databases[id]}
		if pw.Databases == nil {
			pw.Databases = []string{}
		}
		if vm, ok := vmByWorker[id]; ok {
			pw.VMID = &vm
		}
		for _, st := range in.Stacks[id] {
			pw.Stacks = append(pw.Stacks, planStack(in, st, id, affected))
		}
		p.Workers = append(p.Workers, pw)
	}
	if in.MoveStateless {
		assignMoves(&p, in)
	}
	planStayers(&p, in)

	running := 0
	for _, v := range p.ManagedVMs {
		if v.Running {
			running++
		}
	}
	e := &p.EstimatedDowntime
	if running > 0 {
		e.VMShutdownS = estVMShutdownS
		e.VMStartS = estVMStartS
	}
	if in.Kind == OP_PATCH {
		e.InstallS = estInstallBaseS + estInstallPerUpdS*len(p.Updates)
	} else {
		e.InstallS = estRearmS
	}
	e.RebootS = estRebootS
	e.TotalS = e.VMShutdownS + e.InstallS + e.RebootS + e.VMStartS
	p.Ready = len(p.Blockers) == 0
	return p
}
