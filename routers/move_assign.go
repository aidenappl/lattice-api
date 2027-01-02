package routers

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Load-aware move targets (APL-1389) and accepted stateful downtime
// (APL-1388) for server patch and rearm plans.
//
// Each stack on an affected worker gets a memory estimate: the sum of its
// compose memory limits when every service has one, else its containers'
// recent memory use, else DefaultStackMemoryMB. A move_stateless plan then
// assigns the movable stacks greedily, largest first, each to the target
// with the most free memory left after the assignments before it (the
// reported free memory, less what earlier servers of the same rolling plan
// reserve there). A stack no target has room for is a blocker with the
// numbers. A run pins the stored plan's assignments (PlanOptions.Pinned), so
// it moves each stack where the plan said.

// DefaultStackMemoryMB is a stack's memory estimate when its compose sets no
// limits and its containers report no memory use.
const DefaultStackMemoryMB = 512

// Memory estimate sources (PlanStack.MemoryEstimateSource).
const (
	MEM_SOURCE_LIMITS  = "limits"
	MEM_SOURCE_STATS   = "stats"
	MEM_SOURCE_DEFAULT = "default"
)

// Downtime kinds (PlanDowntime.Kind).
const (
	DOWNTIME_STACK    = "stack"
	DOWNTIME_DATABASE = "database"
)

// PlanOptions are a plan's choices beyond its kind and server.
type PlanOptions struct {
	// Rolling is the other servers of the same rolling run.
	Rolling       map[int]bool
	MoveStateless bool
	// AcceptStatefulDowntime: what stays on the server (stacks that won't
	// move, managed databases) goes down with it instead of blocking.
	AcceptStatefulDowntime bool
	// Reserved is memory (MB per worker) earlier servers of the same
	// rolling plan move onto a target.
	Reserved map[int]float64
	// Pinned is the stored plan's assignments (stack id -> worker id) a run
	// keeps while the target is still valid.
	Pinned map[int]int
}

// Apply copies the options onto a planner input.
func (o PlanOptions) Apply(in *ServerOpPlanInput) {
	in.RollingSet = o.Rolling
	in.MoveStateless = o.MoveStateless
	in.AcceptStatefulDowntime = o.AcceptStatefulDowntime
	in.Reserved = o.Reserved
	in.Pinned = o.Pinned
}

// PlanMoveTarget is a worker the plan's movable stacks could go to, with
// the memory the plan assigns it.
type PlanMoveTarget struct {
	WorkerID   int    `json:"worker_id"`
	WorkerName string `json:"worker_name"`
	ServerID   *int   `json:"server_id"`
	// FreeMemoryMB is the worker's last reported free memory (nil: none,
	// so nothing is assigned to it).
	FreeMemoryMB *float64 `json:"free_memory_mb"`
	// ReservedMB is what earlier servers of the same rolling plan move here.
	ReservedMB float64 `json:"reserved_mb"`
	// AssignedMB is what this plan moves here.
	AssignedMB float64 `json:"assigned_mb"`
	// RemainingFreeMB is FreeMemoryMB less ReservedMB and AssignedMB (nil
	// when the worker reports none).
	RemainingFreeMB *float64 `json:"remaining_free_mb"`
	Stacks          []string `json:"stacks"`
}

// PlanDowntime is something that stays on the server and goes down with it
// (APL-1388): a stack that won't move or a managed database. Without
// accept_stateful_downtime each is also a blocker.
type PlanDowntime struct {
	Kind     string `json:"kind"`
	Name     string `json:"name"`
	StackID  *int   `json:"stack_id,omitempty"`
	WorkerID int    `json:"worker_id"`
	Worker   string `json:"worker"`
	Why      string `json:"why"`
}

// composeMemMB reads a compose memory value: a number of bytes, or a string
// with an optional b, k, m, g or t unit (binary, as Docker reads them).
func composeMemMB(v any) (float64, bool) {
	const mib = 1024 * 1024
	switch x := v.(type) {
	case int:
		return float64(x) / mib, x >= 0
	case int64:
		return float64(x) / mib, x >= 0
	case float64:
		return x / mib, x >= 0
	case string:
		s := strings.ToLower(strings.TrimSpace(x))
		i := 0
		for i < len(s) && (s[i] >= '0' && s[i] <= '9' || s[i] == '.') {
			i++
		}
		n, err := strconv.ParseFloat(s[:i], 64)
		if err != nil || n < 0 {
			return 0, false
		}
		unit := strings.TrimSuffix(strings.TrimSuffix(strings.TrimSpace(s[i:]), "ib"), "b")
		mult := map[string]float64{"": 1, "k": 1024, "m": mib, "g": 1024 * mib, "t": 1024 * 1024 * mib}
		if m, ok := mult[unit]; ok {
			return n * m / mib, true
		}
	}
	return 0, false
}

// ComposeMemoryLimitMB sums a compose's memory limits (deploy.resources.
// limits.memory, else mem_limit, times deploy.replicas). It reports false
// unless every service sets one.
func ComposeMemoryLimitMB(compose *string) (float64, bool) {
	if compose == nil {
		return 0, false
	}
	var doc struct {
		Services map[string]struct {
			MemLimit any `yaml:"mem_limit"`
			Deploy   *struct {
				Replicas  *int `yaml:"replicas"`
				Resources *struct {
					Limits *struct {
						Memory any `yaml:"memory"`
					} `yaml:"limits"`
				} `yaml:"resources"`
			} `yaml:"deploy"`
		} `yaml:"services"`
	}
	if yaml.Unmarshal([]byte(*compose), &doc) != nil || len(doc.Services) == 0 {
		return 0, false
	}
	total := 0.0
	for _, svc := range doc.Services {
		var limit any
		replicas := 1
		if d := svc.Deploy; d != nil {
			if d.Replicas != nil {
				replicas = *d.Replicas
			}
			if d.Resources != nil && d.Resources.Limits != nil {
				limit = d.Resources.Limits.Memory
			}
		}
		if limit == nil {
			limit = svc.MemLimit
		}
		mb, ok := composeMemMB(limit)
		if !ok || mb <= 0 {
			return 0, false
		}
		total += mb * float64(replicas)
	}
	return total, true
}

// EstimateStackMemoryMB is a stack's memory estimate and its source:
// compose limits, then recent container memory (statsMB), then the default.
func EstimateStackMemoryMB(compose *string, statsMB *float64) (int, string) {
	if mb, ok := ComposeMemoryLimitMB(compose); ok {
		return int(math.Ceil(mb)), MEM_SOURCE_LIMITS
	}
	if statsMB != nil && *statsMB > 0 {
		return int(math.Ceil(*statsMB)), MEM_SOURCE_STATS
	}
	return DefaultStackMemoryMB, MEM_SOURCE_DEFAULT
}

// NoFitReason is the reason a movable stack has no target with room.
func NoFitReason(needMB int, most float64, worker string) string {
	return fmt.Sprintf("no worker on another server has %d MB free (the most is %d MB on %s)", needMB, int(math.Floor(math.Max(most, 0))), worker)
}

// NoMemoryReason is the reason when no target reports its free memory.
const NoMemoryReason = "no worker on another server reports its free memory"

// assignMoves picks each movable stack's move target (APL-1389): pinned
// assignments first, then largest estimate first (ties: lowest stack id)
// onto the target with the most free memory left (ties: lowest worker id).
// A stack that fits nowhere stops being movable, with the numbers.
func assignMoves(p *ServerOpPlan, in ServerOpPlanInput) {
	type cand struct {
		w, s   int
		pinned *PlanTarget
	}
	remaining := map[int]float64{}
	info := map[int]*PlanMoveTarget{}
	var cands []cand
	for wi := range p.Workers {
		for si := range p.Workers[wi].Stacks {
			ps := &p.Workers[wi].Stacks[si]
			if !ps.Movable {
				continue
			}
			c := cand{w: wi, s: si}
			want, pinned := in.Pinned[ps.StackID]
			for ti := range ps.Targets {
				t := ps.Targets[ti]
				if t.InRollingSet {
					continue
				}
				if pinned && t.WorkerID == want {
					c.pinned = &ps.Targets[ti]
				}
				if info[t.WorkerID] != nil {
					continue
				}
				mt := &PlanMoveTarget{WorkerID: t.WorkerID, WorkerName: t.WorkerName, ServerID: t.ServerID,
					FreeMemoryMB: t.FreeMemoryMB, ReservedMB: in.Reserved[t.WorkerID], Stacks: []string{}}
				if t.FreeMemoryMB != nil {
					remaining[t.WorkerID] = *t.FreeMemoryMB - mt.ReservedMB
				}
				info[t.WorkerID] = mt
			}
			cands = append(cands, c)
		}
	}
	stack := func(c cand) *PlanStack { return &p.Workers[c.w].Stacks[c.s] }
	sort.SliceStable(cands, func(i, j int) bool {
		a, b := stack(cands[i]), stack(cands[j])
		if (cands[i].pinned != nil) != (cands[j].pinned != nil) {
			return cands[i].pinned != nil
		}
		if a.MemoryEstimateMB != b.MemoryEstimateMB {
			return a.MemoryEstimateMB > b.MemoryEstimateMB
		}
		return a.StackID < b.StackID
	})
	assign := func(ps *PlanStack, t PlanTarget) {
		est := float64(ps.MemoryEstimateMB)
		if _, known := remaining[t.WorkerID]; known {
			remaining[t.WorkerID] -= est
			left := remaining[t.WorkerID]
			t.RemainingFreeMB = &left
		}
		mt := info[t.WorkerID]
		mt.AssignedMB += est
		mt.Stacks = append(mt.Stacks, ps.Name)
		ps.MoveTarget, ps.WillMove = &t, true
	}
	for _, c := range cands {
		ps := stack(c)
		if c.pinned != nil {
			assign(ps, *c.pinned)
			continue
		}
		var best *PlanTarget
		for ti := range ps.Targets {
			t := &ps.Targets[ti]
			r, known := remaining[t.WorkerID]
			if t.InRollingSet || !known {
				continue
			}
			if best == nil || r > remaining[best.WorkerID] || (r == remaining[best.WorkerID] && t.WorkerID < best.WorkerID) {
				best = t
			}
		}
		switch {
		case best == nil:
			ps.Reasons = append(ps.Reasons, NoMemoryReason)
		case remaining[best.WorkerID] < float64(ps.MemoryEstimateMB):
			ps.Reasons = append(ps.Reasons, NoFitReason(ps.MemoryEstimateMB, remaining[best.WorkerID], best.WorkerName))
		default:
			assign(ps, *best)
			continue
		}
		ps.Movable = false
	}
	p.MoveTargets = make([]PlanMoveTarget, 0, len(info))
	for id, mt := range info {
		if r, known := remaining[id]; known {
			left := r
			mt.RemainingFreeMB = &left
		}
		p.MoveTargets = append(p.MoveTargets, *mt)
	}
	sort.Slice(p.MoveTargets, func(i, j int) bool { return p.MoveTargets[i].WorkerID < p.MoveTargets[j].WorkerID })
}

// PinnedMoves is a stored plan's assignments (stack id -> worker id).
func PinnedMoves(p ServerOpPlan) map[int]int {
	out := map[int]int{}
	for _, w := range p.Workers {
		for _, st := range w.Stacks {
			if st.WillMove && st.MoveTarget != nil {
				out[st.StackID] = st.MoveTarget.WorkerID
			}
		}
	}
	return out
}

func downtimeKey(d PlanDowntime) string {
	if d.StackID != nil {
		return d.Kind + ":" + strconv.Itoa(*d.StackID)
	}
	return d.Kind + ":" + d.Name + "@" + strconv.Itoa(d.WorkerID)
}

// DowntimeRefusal says why a fresh plan with accept_stateful_downtime can't
// run ("" = it can): it would take down something the stored plan the
// operator accepted did not list.
func DowntimeRefusal(planned, fresh ServerOpPlan) string {
	if !fresh.AcceptStatefulDowntime {
		return ""
	}
	listed := map[string]bool{}
	for _, d := range planned.Downtime {
		listed[downtimeKey(d)] = true
	}
	var extra []string
	for _, d := range fresh.Downtime {
		if !listed[downtimeKey(d)] {
			extra = append(extra, d.Kind+" "+d.Name+" on worker "+d.Worker)
		}
	}
	if len(extra) == 0 {
		return ""
	}
	return "these would go down with the server but the accepted plan did not list them: " + strings.Join(extra, ", ") + ": plan again"
}
