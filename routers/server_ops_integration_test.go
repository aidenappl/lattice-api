//go:build integration

package routers

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/query"
)

// One operation at a time across the fleet, plan expiry, the step log and
// a rolling run's queue (APL-931).
func TestServerOperationsWithDB(t *testing.T) {
	guardDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	rolling := "r-1"
	ins := func(server, idx int, exp time.Time, roll *string) int {
		t.Helper()
		o := query.ServerOperation{PlanID: newUUID(), Kind: OP_PATCH, ServerID: server, RollingID: roll, Plan: json.RawMessage(`{}`), ExpiresAt: exp}
		if roll != nil {
			o.RollingIndex = &idx
		}
		id, err := query.InsertServerOperation(db.DB, o)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	a := ins(1, 0, now.Add(time.Hour), &rolling)
	b := ins(2, 1, now.Add(time.Hour), &rolling)
	c := ins(3, 0, now.Add(time.Hour), nil)
	expired := ins(4, 0, now.Add(-time.Minute), nil)

	if ok, err := query.ClaimServerOperation(db.DB, expired, false, false, now); err != nil || ok {
		t.Fatalf("an expired plan is not claimed: %v %v", ok, err)
	}
	if ok, err := query.ClaimServerOperation(db.DB, a, true, true, now); err != nil || !ok {
		t.Fatalf("claim a: %v %v", ok, err)
	}
	if ok, err := query.QueueServerOperations(db.DB, []int{b}, true, true, now); err != nil || ok {
		t.Fatalf("queueing refuses while something runs: %v %v", ok, err)
	}
	if ok, err := query.ClaimServerOperation(db.DB, c, false, false, now); err != nil || ok {
		t.Fatalf("a second run is refused while one runs: %v %v", ok, err)
	}
	if ok, err := query.ClaimServerOperation(db.DB, a, true, true, now); err != nil || ok {
		t.Fatal("a plan runs once")
	}

	for _, st := range []string{STEP_MAINTENANCE_ON, STEP_DRAIN_CHECK} {
		if err := query.AppendServerOperationStep(db.DB, a, query.OpStep{Step: st, Status: "ok", At: now}); err != nil {
			t.Fatal(err)
		}
	}
	op, err := query.GetServerOperation(db.DB, a)
	if err != nil {
		t.Fatal(err)
	}
	var steps []query.OpStep
	if err := json.Unmarshal(op.Steps, &steps); err != nil || len(steps) != 2 || steps[1].Step != STEP_DRAIN_CHECK || !op.AckUnmanagedVMs || !op.MoveStateless {
		t.Fatalf("steps %s (%v), ack %v", op.Steps, err, op.AckUnmanagedVMs)
	}

	// Queue b behind a: force it as Start would (a is running, so do it
	// directly), then promote after a finishes.
	if _, err := db.DB.Exec("UPDATE server_operations SET status = 'queued' WHERE id = ?", b); err != nil {
		t.Fatal(err)
	}
	if ok, _ := query.PromoteQueuedOperation(db.DB, b, now); ok {
		t.Fatal("promote waits for the running server")
	}
	done := OPS_SUCCEEDED
	if err := query.UpdateServerOperation(db.DB, a, query.OpUpdate{Status: &done, FinishedAt: &now}); err != nil {
		t.Fatal(err)
	}
	next, err := query.NextQueuedOperation(db.DB, rolling)
	if err != nil || next.ID != b {
		t.Fatalf("next %v %v", next, err)
	}
	if ok, err := query.PromoteQueuedOperation(db.DB, b, now); err != nil || !ok {
		t.Fatalf("promote b: %v %v", ok, err)
	}

	interrupted, err := query.InterruptRunningOperations(db.DB, now)
	if err != nil || len(interrupted) != 1 || interrupted[0].ID != b {
		t.Fatalf("interrupt: %v %v", interrupted, err)
	}
	if err := query.CancelQueuedOperations(db.DB, rolling, "x", now); err != nil {
		t.Fatal(err)
	}
	if ops, err := query.ListServerOperations(db.DB, 0, []string{OPS_INTERRUPTED}, 10); err != nil || len(ops) != 1 {
		t.Fatalf("list: %v %v", ops, err)
	}
	if ok, err := query.ClaimServerOperation(db.DB, c, false, false, now); err != nil || !ok {
		t.Fatalf("c can run once nothing else does: %v %v", ok, err)
	}
}
