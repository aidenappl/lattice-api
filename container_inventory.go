package main

import (
	"context"
	"sync"

	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/logger"
	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/structs"
)

// inventoryMissThreshold is how many consecutive container_inventory reports
// (one per heartbeat, 10s by default) a container must be absent from before it
// is marked missing. Two rides out the instant of a blue-green swap or a
// recreate, where the old container is gone and the new one not yet listed.
const inventoryMissThreshold = 2

// inventoryMisses counts consecutive inventories each container was absent
// from, keyed by container id.
var inventoryMisses = struct {
	sync.Mutex
	n map[int]int
}{n: map[int]int{}}

// presentStatuses are the stored statuses that claim a container exists on its
// worker. Only these become missing when the worker says it is gone: pending
// (not created yet), stopped, error and missing already say it isn't serving.
func presentStatus(status string) bool {
	switch structs.ContainerStatus(status) {
	case structs.ContainerStatusRunning, structs.ContainerStatusRestarting, structs.ContainerStatusPaused:
		return true
	}
	return false
}

// inventoryPresentSet is the inventory's names plus each with a legacy 6-char
// deploy suffix stripped, matching how handleContainerSync resolves names.
func inventoryPresentSet(names []string) map[string]bool {
	present := make(map[string]bool, len(names)*2)
	for _, n := range names {
		present[n] = true
		present[stripDeploySuffix(n)] = true
	}
	return present
}

// inventoryBusy is what a container_inventory says is being replaced right
// now: containers a recreate is swapping (busy_containers) and stacks with a
// deployment in progress on the runner (busy_stacks, by stack name), plus the
// stack ids lattice-api itself has in status deploying. Their containers are
// absent from Docker's list for a moment by design, so they are never counted.
type inventoryBusy struct {
	containers map[string]bool
	stackNames map[string]bool
	stackIDs   map[int]bool
}

func (b inventoryBusy) skip(c structs.Container, stackName string) bool {
	return b.containers[c.Name] || b.containers[stripDeploySuffix(c.Name)] ||
		b.stackIDs[c.StackID] || (stackName != "" && b.stackNames[stackName])
}

// containersGoneFromInventory returns the containers that claim to exist but
// have now been absent from inventoryMissThreshold consecutive inventories, and
// updates the miss counters for every container of the worker. A busy
// container's count is reset, so a gap only counts when it spans two
// consecutive heartbeats with no deploy or recreate touching it.
func containersGoneFromInventory(containers []structs.Container, names []string, busy inventoryBusy, stackNames map[int]string) []structs.Container {
	present := inventoryPresentSet(names)
	inventoryMisses.Lock()
	defer inventoryMisses.Unlock()
	var gone []structs.Container
	for _, c := range containers {
		if present[c.Name] || !presentStatus(c.Status) || busy.skip(c, stackNames[c.StackID]) {
			delete(inventoryMisses.n, c.ID)
			continue
		}
		inventoryMisses.n[c.ID]++
		if inventoryMisses.n[c.ID] >= inventoryMissThreshold {
			delete(inventoryMisses.n, c.ID)
			gone = append(gone, c)
		}
	}
	return gone
}

// handleContainerInventory reconciles a worker's full container list
// (container_inventory, each heartbeat) against the stack containers assigned
// to it. container_sync only updates containers that exist, so one removed
// outside a deployment kept its last status: geo-api-1/2 and photon-blue/green
// showed running/healthy for minutes after the runner removed them (APL-963).
// Returns whether any container was marked missing.
func handleContainerInventory(ctx context.Context, workerID int, names []string, busy inventoryBusy) bool {
	containers, err := query.ListAllContainers(db.DB, query.ListAllContainersRequest{WorkerID: &workerID})
	if err != nil {
		logger.ErrorCtx(ctx, "container", "inventory failed to list worker containers", logger.F{"worker_id": workerID, "error": err})
		return false
	}
	if containers == nil {
		return false
	}
	stackNames := map[int]string{}
	if busy.stackIDs == nil {
		busy.stackIDs = map[int]bool{}
	}
	if stacks, err := query.ListStacks(db.DB, query.ListStacksRequest{}); err == nil && stacks != nil {
		for _, st := range *stacks {
			stackNames[st.ID] = st.Name
			if st.Status == "deploying" {
				busy.stackIDs[st.ID] = true
			}
		}
	} else if err != nil {
		// Without stack state a deploy can't be told from a removal: skip
		// this inventory rather than risk marking a deploy missing.
		logger.WarnCtx(ctx, "container", "inventory skipped: stacks unavailable", logger.F{"worker_id": workerID, "error": err})
		return false
	}
	gone := containersGoneFromInventory(*containers, names, busy, stackNames)
	missing := string(structs.ContainerStatusMissing)
	none := "none"
	for _, c := range gone {
		if _, err := query.UpdateContainer(db.DB, c.ID, query.UpdateContainerRequest{Status: &missing, HealthStatus: &none}); err != nil {
			logger.ErrorCtx(ctx, "container", "inventory failed to mark container missing", logger.F{"worker_id": workerID, "container_name": c.Name, "error": err})
			continue
		}
		containerNameCache.Invalidate(c.Name)
		logger.WarnCtx(ctx, "container", "container missing from worker", logger.F{
			"worker_id": workerID, "container_name": c.Name, "stack_id": c.StackID, "previous_status": c.Status,
		})
	}
	return len(gone) > 0
}

// parseInventoryBusy reads the optional busy_containers and busy_stacks
// (runners from APL-963 on; older ones send neither).
func parseInventoryBusy(payload map[string]any) inventoryBusy {
	set := func(key string) map[string]bool {
		out := map[string]bool{}
		raw, _ := payload[key].([]any)
		for _, v := range raw {
			if s, ok := v.(string); ok && s != "" {
				out[s] = true
			}
		}
		return out
	}
	return inventoryBusy{containers: set("busy_containers"), stackNames: set("busy_stacks"), stackIDs: map[int]bool{}}
}

// parseInventoryNames reads container_inventory's container_names. ok is false
// when the field is absent or malformed, so a bad payload is never read as
// "the worker has no containers".
func parseInventoryNames(payload map[string]any) ([]string, bool) {
	raw, ok := payload["container_names"].([]any)
	if !ok {
		return nil, false
	}
	names := make([]string, 0, len(raw))
	for _, v := range raw {
		s, ok := v.(string)
		if !ok {
			return nil, false
		}
		if s != "" {
			names = append(names, s)
		}
	}
	return names, true
}
