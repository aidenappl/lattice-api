//go:build integration

package query

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/aidenappl/lattice-api/structs"
)

func TestVMsLifecycle(t *testing.T) {
	conn := serversDB(t)
	for _, s := range []string{
		`CREATE TABLE stacks (id INT AUTO_INCREMENT PRIMARY KEY, name VARCHAR(255) NOT NULL, worker_id INT NULL, active TINYINT(1) NOT NULL DEFAULT 1)`,
		`CREATE TABLE worker_tokens (id INT AUTO_INCREMENT PRIMARY KEY, worker_id INT NOT NULL, active TINYINT(1) NOT NULL DEFAULT 1)`,
	} {
		if _, err := conn.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	srvID, err := CreateServer(conn, CreateServerRequest{Name: "sterling", Hostname: "sterling"})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)

	// Plans: one used by a VM, one expired and unused.
	for _, id := range []string{"11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"} {
		if err := InsertVMPlan(conn, structs.VMPlan{PlanID: id, SpecHash: "h", Spec: json.RawMessage(`{"vcpu":2}`), ServerID: srvID,
			Fit: "fits", ExpiresAt: now.Add(-48 * time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	planA := "11111111-1111-4111-8111-111111111111"
	if p, err := GetVMPlan(conn, planA); err != nil || p.ServerID != srvID {
		t.Fatalf("plan = %+v %v", p, err)
	}
	req := InsertVMRequest{ServerID: srvID, Image: "ubuntu-2404", MAC: "00:15:5d:00:00:01", PlanID: planA, VCPU: 2, RAMMB: 4096, DiskGB: 40}
	id, err := InsertVM(conn, req)
	if err != nil {
		t.Fatal(err)
	}
	// Idempotency backstop: a second VM for the same plan is refused.
	req.MAC = "00:15:5d:00:00:02"
	if _, err := InsertVM(conn, req); err == nil {
		t.Error("second vm for one plan inserted")
	}
	if v, err := GetVMByPlan(conn, planA); err != nil || v.ID != id || v.Status != structs.VM_PENDING {
		t.Fatalf("by plan = %+v %v", v, err)
	}
	if taken, _ := MACTaken(conn, "00:15:5d:00:00:01"); !taken {
		t.Error("mac not taken")
	}

	res, err := conn.Exec("INSERT INTO workers (name) VALUES ('lattice-vm-1')")
	if err != nil {
		t.Fatal(err)
	}
	wid64, _ := res.LastInsertId()
	wid := int(wid64)
	if err := SetVMIdentity(conn, id, "lattice-vm-1", wid); err != nil {
		t.Fatal(err)
	}
	if taken, _ := VMNameTaken(conn, "lattice-vm-1"); !taken {
		t.Error("name not taken")
	}

	// Lock, steps, updates.
	tx, err := conn.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := LockServer(tx, srvID); err != nil {
		t.Fatal(err)
	}
	if err := LockServer(tx, srvID+100); err != ErrNotFound {
		t.Errorf("lock missing server = %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxVMSteps+3; i++ {
		if err := AppendVMStep(conn, id, VMStep{JobID: "vm-1-create-a", Op: "create", Status: "running", At: now}); err != nil {
			t.Fatal(err)
		}
	}
	status, job := structs.VM_PROVISIONING, "vm-1-create-a"
	ps := json.RawMessage(`{"vcpu":4,"ram_mb":8192,"disk_gb":40}`)
	if err := UpdateVM(conn, id, VMUpdate{Status: &status, JobID: &job, ProvisioningAt: &now, PendingSpec: ps, Error: func() *string { s := "x"; return &s }()}); err != nil {
		t.Fatal(err)
	}
	v, err := GetVM(conn, id)
	if err != nil {
		t.Fatal(err)
	}
	var steps []VMStep
	if err := json.Unmarshal(v.Steps, &steps); err != nil || len(steps) != maxVMSteps {
		t.Errorf("steps = %d %v", len(steps), err)
	}
	if v.Status != status || v.ProvisioningAt == nil || len(v.PendingSpec) == 0 || v.Error == nil {
		t.Errorf("vm = %+v", v)
	}
	if err := UpdateVM(conn, id, VMUpdate{ClearPendingSpec: true, ClearError: true}); err != nil {
		t.Fatal(err)
	}
	if v, _ = GetVM(conn, id); len(v.PendingSpec) != 0 || v.Error != nil {
		t.Errorf("clear failed: %+v", v)
	}
	if j, err := GetJoiningVMByWorker(conn, wid); err != nil || j.ID != id {
		t.Errorf("joining = %+v %v", j, err)
	}
	if list, err := ListVMs(conn, ListVMsFilter{ServerID: &srvID, Statuses: []string{structs.VM_PROVISIONING}}); err != nil || len(list) != 1 {
		t.Errorf("list = %d %v", len(list), err)
	}

	// Destroy-blocked data: active stacks on the worker.
	if _, err := conn.Exec("INSERT INTO stacks (name, worker_id, active) VALUES ('web', ?, 1), ('old', ?, 0)", wid, wid); err != nil {
		t.Fatal(err)
	}
	if names, err := ActiveStacksOnWorker(conn, wid); err != nil || len(names) != 1 || names[0] != "web" {
		t.Errorf("stacks = %v %v", names, err)
	}
	if _, err := conn.Exec("INSERT INTO worker_tokens (worker_id) VALUES (?), (?)", wid, wid); err != nil {
		t.Fatal(err)
	}
	if err := DeactivateWorkerTokens(conn, wid); err != nil {
		t.Fatal(err)
	}
	var active int
	if err := conn.QueryRow("SELECT COUNT(*) FROM worker_tokens WHERE active = 1").Scan(&active); err != nil || active != 0 {
		t.Errorf("active tokens = %d %v", active, err)
	}

	// Plan purge keeps the plan a VM was made from.
	if n, err := PurgeVMPlans(conn, now.Add(-24*time.Hour)); err != nil || n != 1 {
		t.Errorf("purged = %d %v", n, err)
	}
	if _, err := GetVMPlan(conn, planA); err != nil {
		t.Errorf("used plan purged: %v", err)
	}
	destroyed := structs.VM_DESTROYED
	if err := UpdateVM(conn, id, VMUpdate{Status: &destroyed}); err != nil {
		t.Fatal(err)
	}
	if list, _ := ListVMs(conn, ListVMsFilter{}); len(list) != 0 {
		t.Errorf("destroyed vm listed by default")
	}
}
