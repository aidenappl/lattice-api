package routers

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/logger"
	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/socket"
)

// Stateless stack moves for patch and rearm runs (APL-931, move_stateless).
// A move points the stack at its target worker, deploys it there through the
// normal deploy path, waits for the deployment, then stops and removes the
// old containers on the source worker with the runner's remove command.

// StackMove is one stack a run moves.
type StackMove struct {
	StackID    int    `json:"stack_id"`
	Name       string `json:"name"`
	FromWorker int    `json:"from_worker_id"`
	ToWorker   int    `json:"to_worker_id"`
	ToName     string `json:"to_worker_name"`
	// EphemeralVolumes start empty on the target (APL-1376); the old
	// worker keeps its copy until pruned.
	EphemeralVolumes []string `json:"ephemeral_volumes,omitempty"`
}

// MoveResult is how one move went.
type MoveResult struct {
	StackMove
	DeploymentID int    `json:"deployment_id,omitempty"`
	Status       string `json:"status"` // moved or failed
	Error        string `json:"error,omitempty"`
	// Stage is where a failed move stopped: precheck, set_worker, deploy,
	// wait_deployed or remove_old.
	Stage string `json:"stage,omitempty"`
	// WorkerReverted: the deploy to the target was refused or ended failed
	// or rolled_back, so the stack's worker_id was set back to the source,
	// where its containers still run (nothing is redeployed). A stack
	// deployed on the target, or whose deployment there is still in flight,
	// is never moved back.
	WorkerReverted bool `json:"worker_reverted,omitempty"`
}

// StackMover is what a move needs from the rest of Lattice. liveMover is
// the real one; tests pass fakes.
type StackMover interface {
	WorkerConnected(workerID int) bool
	SetStackWorker(ctx context.Context, stackID, workerID int) error
	Deploy(ctx context.Context, stackID int, userID *int, initiator string) (deploymentID int, err error)
	DeploymentStatus(ctx context.Context, deploymentID int) (string, error)
	RemoveOldContainers(ctx context.Context, workerID, stackID int) error
}

// MoveEmitter records a move event (server.patch.move.<status>).
type MoveEmitter func(status string, m StackMove, detail map[string]any)

// RunStackMoves moves stacks one at a time and stops at the first failure:
// the run is then blocked before any host change, and the stacks already
// moved stay where they are. It returns every attempted move.
func RunStackMoves(ctx context.Context, moves []StackMove, m StackMover, userID *int, initiator string,
	timeout, poll time.Duration, emit MoveEmitter) ([]MoveResult, error) {
	out := make([]MoveResult, 0, len(moves))
	for _, mv := range moves {
		emit("started", mv, nil)
		res := moveOne(ctx, mv, m, userID, initiator, timeout, poll)
		out = append(out, res)
		if res.Status != "moved" {
			emit("failed", mv, map[string]any{"stage": res.Stage, "error": res.Error, "deployment_id": res.DeploymentID,
				"worker_reverted": res.WorkerReverted})
			return out, fmt.Errorf("moving stack %s to worker %s failed at %s: %s", mv.Name, mv.ToName, res.Stage, res.Error)
		}
		emit("succeeded", mv, map[string]any{"deployment_id": res.DeploymentID})
	}
	return out, nil
}

func moveOne(ctx context.Context, mv StackMove, m StackMover, userID *int, initiator string, timeout, poll time.Duration) MoveResult {
	res := MoveResult{StackMove: mv, Status: "failed"}
	fail := func(stage string, err error) MoveResult {
		res.Stage, res.Error = stage, err.Error()
		return res
	}
	// The old containers must be removable, or the stack would run twice
	// when the source comes back.
	if !m.WorkerConnected(mv.FromWorker) {
		return fail("precheck", errors.New("the source worker is not connected, so its containers can't be removed"))
	}
	if !m.WorkerConnected(mv.ToWorker) {
		return fail("precheck", errors.New("the target worker is not connected"))
	}
	revert := func() {
		if err := m.SetStackWorker(ctx, mv.StackID, mv.FromWorker); err != nil {
			logger.WarnCtx(ctx, "server", "could not set a failed move's stack back to its source worker", logger.F{"stack_id": mv.StackID, "error": err})
			return
		}
		forgetMovedAway(mv.FromWorker, mv.StackID)
		res.WorkerReverted = true
	}
	// From here the source's reports about this stack's containers are
	// stale: they must not overwrite what the target reports.
	markMovedAway(mv.FromWorker, mv.StackID)
	if err := m.SetStackWorker(ctx, mv.StackID, mv.ToWorker); err != nil {
		forgetMovedAway(mv.FromWorker, mv.StackID)
		return fail("set_worker", err)
	}
	id, err := m.Deploy(ctx, mv.StackID, userID, initiator)
	if err != nil {
		revert()
		return fail("deploy", err)
	}
	res.DeploymentID = id
	deadline := time.Now().Add(timeout)
	for {
		st, err := m.DeploymentStatus(ctx, id)
		if err != nil {
			// The deployment may still finish on the target: leave the
			// stack there for a person to check.
			return fail("wait_deployed", err)
		}
		if st == "deployed" {
			break
		}
		if st == "failed" || st == "rolled_back" {
			revert()
			return fail("wait_deployed", fmt.Errorf("deployment %d ended %s", id, st))
		}
		if time.Now().After(deadline) {
			// Still in flight on the target: left there (never moved back).
			return fail("wait_deployed", fmt.Errorf("deployment %d was not deployed within %s; it may still finish on the target", id, timeout))
		}
		select {
		case <-ctx.Done():
			return fail("wait_deployed", ctx.Err())
		case <-time.After(poll):
		}
	}
	// Deployed on the target: the stack has moved. A failure removing the
	// old containers still fails the run, but never moves it back.
	if err := m.RemoveOldContainers(ctx, mv.FromWorker, mv.StackID); err != nil {
		return fail("remove_old", err)
	}
	res.Status, res.Stage = "moved", ""
	return res
}

// ---- moved-away guard ----

// While and after a stack moves, its old containers on the source worker
// still exist for a moment (and are then removed). Their container_status and
// container_sync reports carry the same container names as the target's, so
// they would overwrite the target's state ("stopped" after the remove). The
// guard drops reports about a stack from a worker it moved away from.

const movedAwayTTL = 30 * time.Minute

var movedAway = struct {
	sync.Mutex
	m map[[2]int]time.Time
}{m: map[[2]int]time.Time{}}

func markMovedAway(workerID, stackID int) {
	movedAway.Lock()
	defer movedAway.Unlock()
	movedAway.m[[2]int{workerID, stackID}] = time.Now().Add(movedAwayTTL)
}

func forgetMovedAway(workerID, stackID int) {
	movedAway.Lock()
	defer movedAway.Unlock()
	delete(movedAway.m, [2]int{workerID, stackID})
}

// StackMovedAwayFrom reports whether a patch run recently moved the stack off
// the worker, so the worker's reports about its containers are stale.
func StackMovedAwayFrom(workerID, stackID int) bool {
	movedAway.Lock()
	defer movedAway.Unlock()
	k := [2]int{workerID, stackID}
	until, ok := movedAway.m[k]
	if !ok {
		return false
	}
	if time.Now().After(until) {
		delete(movedAway.m, k)
		return false
	}
	return true
}

// ---- the live mover ----

// liveMover moves stacks with the database, the deploy path and the worker
// hub.
type liveMover struct {
	deploy *DeployHandler
	hub    *socket.WorkerHub
}

func (l liveMover) WorkerConnected(workerID int) bool {
	return l.hub != nil && l.hub.IsConnected(workerID)
}

func (l liveMover) SetStackWorker(_ context.Context, stackID, workerID int) error {
	w := workerID
	_, err := query.UpdateStack(db.DB, stackID, query.UpdateStackRequest{WorkerID: &w})
	return err
}

func (l liveMover) Deploy(ctx context.Context, stackID int, userID *int, initiator string) (int, error) {
	if l.deploy == nil {
		return 0, errors.New("no deploy handler")
	}
	stack, err := query.GetStackByID(db.DB, stackID)
	if err != nil {
		return 0, err
	}
	res, derr := l.deploy.DeployStack(ctx, stack, DeployOptions{UserID: userID, Initiator: initiator})
	if derr != nil {
		return 0, derr
	}
	return res.Deployment.ID, nil
}

func (l liveMover) DeploymentStatus(_ context.Context, deploymentID int) (string, error) {
	d, err := query.GetDeploymentByID(db.DB, deploymentID)
	if err != nil {
		return "", err
	}
	return d.Status, nil
}

// RemoveOldContainers sends the runner's remove (stop, then remove) for each
// of the stack's containers to the source worker, as deleting a stack does.
func (l liveMover) RemoveOldContainers(ctx context.Context, workerID, stackID int) error {
	containers, err := query.ListContainersByStack(db.DB, stackID)
	if err != nil {
		return err
	}
	if containers == nil {
		return nil
	}
	for _, c := range *containers {
		if err := l.hub.SendJSONToWorker(workerID, socket.NewCommand(ctx, socket.MsgRemove, map[string]any{
			"container_name": c.Name,
			"container_id":   c.ID,
		})); err != nil {
			return fmt.Errorf("remove %s on worker %d: %w", c.Name, workerID, err)
		}
	}
	return nil
}
