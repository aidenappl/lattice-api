package routers

import (
	"encoding/json"
	"sort"
	"strings"

	"github.com/aidenappl/lattice-api/socket"
	"github.com/aidenappl/lattice-api/structs"
	"gopkg.in/yaml.v3"
)

// Server patch / licence rearm planning (APL-931). Pure: BuildServerOpPlan
// is table-tested. v1 never moves stacks: the plan says where each affected
// stack could go, and the run is refused while any affected worker still
// holds a stack or a managed database (the operator moves them first).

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
	Kind              string              `json:"kind"`
	ServerID          int                 `json:"server_id"`
	ServerName        string              `json:"server_name"`
	Updates           []PlanUpdate        `json:"updates"`
	RebootRequired    bool                `json:"reboot_required"`
	Licence           *socket.HostLicence `json:"licence,omitempty"`
	ManagedVMs        []PlanVM            `json:"managed_vms"`
	Workers           []PlanWorker        `json:"workers"`
	UnmanagedVMs      []PlanUnmanagedVM   `json:"unmanaged_vms"`
	RequiresAck       bool                `json:"requires_unmanaged_ack"`
	Blockers          []string            `json:"blockers"`
	Ready             bool                `json:"ready"`
	EstimatedDowntime PlanEstimate        `json:"estimated_downtime"`
}

// PlanInputWorker is a worker the planner knows about.
type PlanInputWorker struct {
	ID        int
	Name      string
	ServerID  *int
	Active    bool
	Connected bool
	Labels    map[string]string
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
// (its data would stay behind).
func StackMoveBlockers(compose *string) []string {
	if compose == nil || strings.TrimSpace(*compose) == "" {
		return nil
	}
	var doc struct {
		Services map[string]struct {
			Volumes []any `yaml:"volumes"`
		} `yaml:"services"`
		Volumes map[string]any `yaml:"volumes"`
	}
	if err := yaml.Unmarshal([]byte(*compose), &doc); err != nil {
		return []string{"compose does not parse"}
	}
	var out []string
	if len(doc.Volumes) > 0 {
		out = append(out, "named volumes")
	}
	names := make([]string, 0, len(doc.Services))
	for n := range doc.Services {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if len(doc.Services[n].Volumes) > 0 {
			out = append(out, "service "+n+" mounts volumes")
		}
	}
	return out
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

// BuildServerOpPlan plans a patch or rearm of one server.
func BuildServerOpPlan(in ServerOpPlanInput) ServerOpPlan {
	p := ServerOpPlan{Kind: in.Kind, ServerID: in.Server.ID, ServerName: in.Server.Name, Licence: in.Licence,
		Updates: []PlanUpdate{}, ManagedVMs: []PlanVM{}, Workers: []PlanWorker{}, UnmanagedVMs: []PlanUnmanagedVM{}, Blockers: []string{}}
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
		pv := PlanVM{VMID: v.ID, Name: v.Name, Status: v.Status, WorkerID: v.WorkerID}
		if o, ok := observed[v.ID]; ok {
			pv.State = derefStr(o.State)
			pv.Running = stateRunning(pv.State)
		}
		p.ManagedVMs = append(p.ManagedVMs, pv)
		if v.WorkerID != nil {
			vmByWorker[*v.WorkerID] = v.ID
		}
	}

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
			ps := PlanStack{StackID: st.ID, Name: st.Name, WorkerID: id, Targets: []PlanTarget{}}
			ps.Reasons = StackMoveBlockers(st.ComposeYAML)
			outside := 0
			for _, cand := range in.Workers {
				if affected[cand.ID] || !cand.Active || !cand.Connected || !placementOK(st.PlacementConstraints, cand.Labels) {
					continue
				}
				if cand.ServerID != nil && *cand.ServerID == in.Server.ID {
					continue
				}
				t := PlanTarget{WorkerID: cand.ID, WorkerName: cand.Name, ServerID: cand.ServerID}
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
			pw.Stacks = append(pw.Stacks, ps)
			block("stack " + st.Name + " is on worker " + w.Name + ": move it to a worker on another server first")
		}
		for _, d := range pw.Databases {
			block("managed database " + d + " is on worker " + w.Name + ": it goes down with the server; move or stop it first")
		}
		p.Workers = append(p.Workers, pw)
	}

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
