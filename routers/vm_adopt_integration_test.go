//go:build integration

package routers

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/socket"
	"github.com/aidenappl/lattice-api/structs"
)

// adoptDB is guardDB plus the worker columns adopt reads.
func adoptDB(t *testing.T) {
	t.Helper()
	conn := guardDB(t)
	for _, s := range []string{
		`ALTER TABLE workers ADD COLUMN hostname VARCHAR(255) NOT NULL DEFAULT '', ADD COLUMN ip_address VARCHAR(64) NULL,
			ADD COLUMN status VARCHAR(32) NOT NULL DEFAULT 'offline', ADD COLUMN os VARCHAR(64) NULL, ADD COLUMN arch VARCHAR(64) NULL,
			ADD COLUMN docker_version VARCHAR(64) NULL, ADD COLUMN runner_version VARCHAR(64) NULL, ADD COLUMN last_heartbeat_at DATETIME NULL,
			ADD COLUMN labels TEXT NULL, ADD COLUMN pending_action VARCHAR(64) NULL,
			ADD COLUMN updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP, ADD COLUMN inserted_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP`,
	} {
		if _, err := conn.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
}

// answerLast waits for the next command of msgType and answers it through
// OnJobStatus as the host would.
func answerLast(t *testing.T, s *VMService, hosts *fakeHosts, serverID int, msgType, status, hostErr string, detail any) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		hosts.mu.Lock()
		var job string
		if n := len(hosts.sent); n > 0 && hosts.sent[n-1].Type == msgType {
			job, _ = hosts.sent[n-1].Payload["job_id"].(string)
			hosts.sent = nil
		}
		hosts.mu.Unlock()
		if job != "" {
			b, _ := json.Marshal(detail)
			s.OnJobStatus(context.Background(), serverID, socket.HostJobStatus{JobID: job, Status: status, Error: hostErr, Detail: b})
			return job
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no %s sent", msgType)
	return ""
}

// TestAdoptAndReleaseFlow (APL-1369): adopt matches the worker by IP, binds
// it once the host answers, refuses a second adopt and destroy; release
// unbinds it; adopting again revives the row; a refused or unanswered adopt
// ends destroyed ("adopt failed").
func TestAdoptAndReleaseFlow(t *testing.T) {
	adoptDB(t)
	ctx := context.Background()
	srv, err := query.CreateServer(db.DB, query.CreateServerRequest{Name: "sterling", Hostname: "STERLING"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB.Exec(`UPDATE servers SET writable_modules = '["hyperv"]' WHERE id = ?`, srv); err != nil {
		t.Fatal(err)
	}
	hv1, hv2 := "0f8fad5b-d9cb-469f-a165-70867728950e", "7c9e6679-7425-40de-944b-e07fc1f90ae7"
	observe := func(marker *int) {
		t.Helper()
		run := "Running"
		if err := query.ReplaceServerVMs(db.DB, srv, []structs.ServerVM{
			{HVID: hv1, Name: "APLB Worker 1", State: &run, VCPUs: 4, StartupMB: 8192, LatticeVMID: marker, Managed: marker != nil,
				IPs: []string{"10.15.10.21"}, MACs: []string{"00:15:5d:0a:0b:0c"}},
			{HVID: hv2, Name: "dc01", State: &run, VCPUs: 2, StartupMB: 4096, IPs: []string{}, MACs: []string{}},
		}, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
	}
	observe(nil)
	res, err := db.DB.Exec(`INSERT INTO workers (name, hostname, ip_address, active) VALUES ('worker-1', 'worker-1', '10.15.10.21', 1), ('geo-worker', 'geo', '10.15.10.22', 1)`)
	if err != nil {
		t.Fatal(err)
	}
	first, _ := res.LastInsertId()
	w1 := int(first)

	hosts := &fakeHosts{connected: map[int]bool{srv: true}}
	s := &VMService{HostHub: hosts, AdoptWait: 3 * time.Second}
	actor := VMActor{}
	status := func(err error) int {
		var ve *VMError
		if errors.As(err, &ve) {
			return ve.Status
		}
		return 0
	}

	// Refusals before anything is written.
	if _, err := s.Adopt(ctx, actor, srv, hv1, VMAdoptRequest{}); status(err) != 400 {
		t.Fatalf("no reason: %v", err)
	}
	if _, err := s.Adopt(ctx, actor, srv, "not-a-guid", VMAdoptRequest{Reason: "x"}); status(err) != 400 {
		t.Fatalf("bad hv_id: %v", err)
	}
	if _, err := s.Adopt(ctx, actor, srv, hv2, VMAdoptRequest{Reason: "x"}); status(err) != 409 {
		t.Fatalf("no mac reported: %v", err)
	}
	if _, err := s.Adopt(ctx, actor, srv, "11111111-2222-4333-8444-555555555555", VMAdoptRequest{Reason: "x"}); status(err) != 404 {
		t.Fatalf("unknown vm: %v", err)
	}
	if n, _ := query.ListVMs(db.DB, query.ListVMsFilter{IncludeDestroyed: true}); len(n) != 0 {
		t.Fatalf("refusals wrote rows: %+v", n)
	}

	// Adopt: matched by IP, online and bound once the host answers.
	type out struct {
		r   *VMAdoptResult
		err error
	}
	done := make(chan out, 1)
	go func() {
		r, err := s.Adopt(ctx, actor, srv, hv1, VMAdoptRequest{Reason: "bring it in"})
		done <- out{r, err}
	}()
	answerLast(t, s, hosts, srv, socket.MsgVMAdopt, "succeeded", "", map[string]any{"hv_id": hv1, "state": "Running"})
	o := <-done
	if o.err != nil || !o.r.Done || o.r.WorkerMatch.By != "ip" || *o.r.WorkerMatch.WorkerID != w1 {
		t.Fatalf("adopt = %+v, %v", o.r, o.err)
	}
	vm := o.r.VM
	if vm.Status != structs.VM_ONLINE || !vm.Adopted() || vm.MAC != "00:15:5d:0a:0b:0c" || vm.VCPU != 4 || vm.RAMMB != 8192 ||
		vm.IP == nil || *vm.IP != "10.15.10.21" || vm.WorkerID == nil || *vm.WorkerID != w1 {
		t.Fatalf("adopted vm = %+v", vm)
	}
	w, _ := query.GetWorkerByID(db.DB, w1)
	if w.ServerID == nil || *w.ServerID != srv {
		t.Fatalf("worker server_id = %v", w.ServerID)
	}
	observe(&vm.ID)

	if _, err := s.Adopt(ctx, actor, srv, hv1, VMAdoptRequest{Reason: "again"}); status(err) != 409 {
		t.Fatalf("second adopt: %v", err)
	}
	if err := s.Destroy(ctx, actor, vm, ""); status(err) != 409 {
		t.Fatalf("destroy of an adopted vm: %v", err)
	}
	if _, err := s.Resize(ctx, actor, vm, VMSpec{VCPU: 8, RAMMB: 8192}); status(err) != 409 {
		t.Fatalf("resize of an adopted vm: %v", err)
	}

	// Release: destroyed "released", the worker unbound, the host asked.
	rel := make(chan error, 1)
	go func() {
		_, err := s.Release(ctx, vm)
		rel <- err
	}()
	answerLast(t, s, hosts, srv, socket.MsgVMRelease, "succeeded", "", map[string]any{"hv_id": hv1})
	if err := <-rel; err != nil {
		t.Fatal(err)
	}
	gone, _ := query.GetVM(db.DB, vm.ID)
	if gone.Status != structs.VM_DESTROYED || gone.DestroyReason == nil || *gone.DestroyReason != DestroyReasonReleased || gone.DestroyedAt == nil {
		t.Fatalf("released vm = %+v", gone)
	}
	if w, _ := query.GetWorkerByID(db.DB, w1); w.ServerID != nil {
		t.Fatalf("worker still bound: %v", *w.ServerID)
	}
	observe(nil)

	// Adopt again with an explicit worker; the host refuses: the same row,
	// destroyed "adopt failed".
	w2 := w1 + 1
	go func() {
		r, err := s.Adopt(ctx, actor, srv, hv1, VMAdoptRequest{WorkerID: &w2, Reason: "again"})
		done <- out{r, err}
	}()
	answerLast(t, s, hosts, srv, socket.MsgVMAdopt, "failed", socket.VMErrAlreadyAdopted, map[string]any{"other_lattice_vm_id": 99})
	o = <-done
	if status(o.err) != 409 || o.r == nil || !o.r.Revived || o.r.VM.ID != vm.ID || o.r.WorkerMatch.By != "explicit" {
		t.Fatalf("refused re-adopt = %+v, %v", o.r, o.err)
	}
	failed, _ := query.GetVM(db.DB, vm.ID)
	if failed.Status != structs.VM_DESTROYED || failed.DestroyReason == nil || *failed.DestroyReason != DestroyReasonAdoptFailed {
		t.Fatalf("failed adopt = %+v", failed)
	}

	// Unanswered: 202-style (Done false), then the sweep fails it.
	s.AdoptWait = 50 * time.Millisecond
	r, err := s.Adopt(ctx, actor, srv, hv1, VMAdoptRequest{Reason: "quiet host"})
	if err != nil || r.Done || r.VM.Status != structs.VM_PENDING || r.VM.ID != vm.ID {
		t.Fatalf("unanswered adopt = %+v, %v", r, err)
	}
	if _, err := s.Release(ctx, r.VM); status(err) != 409 {
		t.Fatalf("release while adopting: %v", err)
	}
	s.expireAdoptions(ctx, time.Now().UTC().Add(VMAdoptTimeout+time.Minute))
	if v, _ := query.GetVM(db.DB, vm.ID); v.Status != structs.VM_DESTROYED {
		t.Fatalf("stuck adopt = %+v", v)
	}
	if rows, _ := query.ListVMs(db.DB, query.ListVMsFilter{IncludeDestroyed: true}); len(rows) != 1 {
		t.Fatalf("one row throughout: %d", len(rows))
	}
}
