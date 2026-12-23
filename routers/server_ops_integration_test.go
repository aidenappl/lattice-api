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

	if ok, err := query.StartServerOperations(db.DB, []int{expired}, []int{4}, false, false, now); err != nil || ok {
		t.Fatalf("an expired plan is not started: %v %v", ok, err)
	}
	// A rolling run starts its first server and queues the rest in one go
	// (APL-1024: before, the queue step refused because the first one ran).
	if ok, err := query.StartServerOperations(db.DB, []int{a, b}, []int{1, 2}, true, true, now); err != nil || !ok {
		t.Fatalf("start a, queue b: %v %v", ok, err)
	}
	if op, _ := query.GetServerOperation(db.DB, b); op == nil || op.Status != OPS_QUEUED || !op.AckUnmanagedVMs || !op.MoveStateless {
		t.Fatalf("b is queued: %+v", op)
	}
	if ok, err := query.StartServerOperations(db.DB, []int{c}, []int{3}, false, false, now); err != nil || ok {
		t.Fatalf("a second patch is refused while one runs: %v %v", ok, err)
	}
	if ok, err := query.StartServerOperations(db.DB, []int{a}, []int{1}, true, true, now); err != nil || ok {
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

	// Promote b once a finishes.
	if ok, _ := query.PromoteQueuedOperation(db.DB, b, 2, now); ok {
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
	if ok, err := query.PromoteQueuedOperation(db.DB, b, 2, now); err != nil || !ok {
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
	if ok, err := query.StartServerOperations(db.DB, []int{c}, []int{3}, false, false, now); err != nil || !ok {
		t.Fatalf("c can run once nothing else does: %v %v", ok, err)
	}
}

// Agent updates and image builds (APL-1024): one operation per server, they
// do not block patching other servers, a patch on their server waits, and an
// API restart leaves them running (the host still reports).
func TestTrackedOperationsWithDB(t *testing.T) {
	guardDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	track := func(kind string, server int) (int, bool) {
		t.Helper()
		id, ok, err := query.InsertTrackedOperation(db.DB, query.ServerOperation{PlanID: newUUID(), Kind: kind, ServerID: server, Plan: json.RawMessage(`{}`)}, now)
		if err != nil {
			t.Fatal(err)
		}
		return id, ok
	}
	upd, ok := track(OP_AGENT_UPDATE, 11)
	if !ok {
		t.Fatal("agent update on an idle server")
	}
	if op, _ := query.GetServerOperation(db.DB, upd); op == nil || op.Status != OPS_RUNNING || op.StartedAt == nil {
		t.Fatalf("tracked op runs at once: %+v", op)
	}
	if _, ok := track(OP_IMAGE_BUILD, 11); ok {
		t.Fatal("a build is refused while the agent updates on that server")
	}
	if _, ok := track(OP_IMAGE_BUILD, 12); !ok {
		t.Fatal("a build on another server is fine")
	}
	plan := func(server int) int {
		id, err := query.InsertServerOperation(db.DB, query.ServerOperation{PlanID: newUUID(), Kind: OP_PATCH, ServerID: server, Plan: json.RawMessage(`{}`), ExpiresAt: now.Add(time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	if ok, err := query.StartServerOperations(db.DB, []int{plan(11)}, []int{11}, false, false, now); err != nil || ok {
		t.Fatalf("a patch waits for the update on its server: %v %v", ok, err)
	}
	p13 := plan(13)
	if ok, err := query.StartServerOperations(db.DB, []int{p13}, []int{13}, false, false, now); err != nil || !ok {
		t.Fatalf("a patch elsewhere runs alongside: %v %v", ok, err)
	}
	if _, ok := track(OP_AGENT_UPDATE, 13); ok {
		t.Fatal("an agent update waits for the patch on its server")
	}
	interrupted, err := query.InterruptRunningOperations(db.DB, now)
	if err != nil || len(interrupted) != 1 || interrupted[0].ID != p13 {
		t.Fatalf("only the patch is interrupted: %v %v", interrupted, err)
	}
	stale, err := query.ListRunningOperationsOfKinds(db.DB, []string{OP_AGENT_UPDATE, OP_IMAGE_BUILD}, now.Add(time.Second))
	if err != nil || len(stale) != 2 {
		t.Fatalf("running tracked ops: %v %v", stale, err)
	}
	if err := query.SetServerAgentOutdatedSince(db.DB, 999, &now); err != nil {
		t.Fatal(err)
	}
}
