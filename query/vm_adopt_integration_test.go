//go:build integration

package query

import (
	"testing"
	"time"

	"github.com/aidenappl/lattice-api/structs"
)

// TestAdoptedVMLifecycle (APL-1369): an adopted row is inserted pending,
// found by hv_id, never a joining VM, released (destroyed), then revived with
// the same id when adopted again.
func TestAdoptedVMLifecycle(t *testing.T) {
	conn := serversDB(t)
	srvID, err := CreateServer(conn, CreateServerRequest{Name: "sterling", Hostname: "sterling"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := conn.Exec("INSERT INTO workers (name) VALUES ('worker-1')")
	if err != nil {
		t.Fatal(err)
	}
	wid64, _ := res.LastInsertId()
	wid := int(wid64)
	now := time.Now().UTC().Truncate(time.Second)
	hv := "0f8fad5b-d9cb-469f-a165-70867728950e"
	ip := "10.15.10.21"
	r := AdoptVMRequest{ServerID: srvID, HVID: hv, Name: "APLB Worker 1", MAC: "00:15:5d:0a:0b:0c", IP: &ip, WorkerID: &wid,
		VCPU: 4, RAMMB: 8192, DiskGB: 127, JobID: "vm-0-adopt-x", Reason: "bring it in", At: now}

	id, err := InsertAdoptedVM(conn, r, "33333333-3333-4333-8333-333333333333")
	if err != nil {
		t.Fatal(err)
	}
	v, err := GetVM(conn, id)
	if err != nil || v.Origin != structs.VM_ORIGIN_ADOPTED || !v.Adopted() || v.Status != structs.VM_PENDING || v.Image != "adopted" ||
		v.DiskGB != 127 || v.HVID == nil || *v.HVID != hv || v.WorkerID == nil || *v.WorkerID != wid {
		t.Fatalf("adopted row = %+v, %v", v, err)
	}
	if got, err := GetLiveVMByHVID(conn, srvID, hv); err != nil || got.ID != id {
		t.Fatalf("by hv_id = %+v, %v", got, err)
	}
	if got, err := GetLiveVMByWorker(conn, wid); err != nil || got.ID != id {
		t.Fatalf("by worker = %+v, %v", got, err)
	}
	// Its runner registering is not a join: adopted VMs never take the seed path.
	if _, err := GetJoiningVMByWorker(conn, wid); err != ErrNotFound {
		t.Errorf("adopted vm found as joining: %v", err)
	}
	if taken, _ := MACTakenByOther(conn, r.MAC, 0); !taken {
		t.Error("mac not taken")
	}
	if taken, _ := MACTakenByOther(conn, r.MAC, id); taken {
		t.Error("mac taken by itself")
	}
	if stuck, err := StuckAdoptions(conn, now.Add(time.Minute)); err != nil || len(stuck) != 1 {
		t.Errorf("stuck = %+v, %v", stuck, err)
	}
	if stuck, _ := StuckAdoptions(conn, now.Add(-time.Minute)); len(stuck) != 0 {
		t.Errorf("fresh adopt counted stuck: %+v", stuck)
	}

	// Released: destroyed, no longer live, the worker unbound.
	if err := SetWorkerServer(conn, wid, srvID); err != nil {
		t.Fatal(err)
	}
	st := structs.VM_DESTROYED
	if err := UpdateVM(conn, id, VMUpdate{Status: &st, DestroyedAt: &now}); err != nil {
		t.Fatal(err)
	}
	if err := ClearWorkerServer(conn, wid); err != nil {
		t.Fatal(err)
	}
	var sid *int
	if err := conn.QueryRow("SELECT server_id FROM workers WHERE id = ?", wid).Scan(&sid); err != nil || sid != nil {
		t.Errorf("worker server_id = %v, %v", sid, err)
	}
	if _, err := GetLiveVMByHVID(conn, srvID, hv); err != ErrNotFound {
		t.Errorf("released vm still live: %v", err)
	}
	rel, err := GetReleasedAdoptedVM(conn, srvID, hv)
	if err != nil || rel.ID != id {
		t.Fatalf("released = %+v, %v", rel, err)
	}

	// Adopted again: the same row comes back.
	r.JobID, r.WorkerID, r.DiskGB = "vm-1-adopt-y", nil, 0
	if err := ReviveAdoptedVM(conn, id, r); err != nil {
		t.Fatal(err)
	}
	v, err = GetVM(conn, id)
	if err != nil || v.Status != structs.VM_PENDING || v.DestroyedAt != nil || v.WorkerID != nil || v.DiskGB != 0 {
		t.Fatalf("revived = %+v, %v", v, err)
	}
	if _, err := GetReleasedAdoptedVM(conn, srvID, hv); err != ErrNotFound {
		t.Errorf("revived row still released: %v", err)
	}
	// Reviving a live row is a no-op.
	r.Name = "renamed"
	if err := ReviveAdoptedVM(conn, id, r); err != nil {
		t.Fatal(err)
	}
	if v, _ := GetVM(conn, id); v.Name == "renamed" {
		t.Error("revived a live row")
	}
}
