//go:build integration

package query

import (
	"errors"
	"testing"
	"time"
)

// APL-930: the seed-token rotation columns (migration 038) round-trip, and
// GetVMRotatingToToken finds only unfinished rotations.
func TestVMTokenRotationColumns(t *testing.T) {
	conn := serversDB(t)
	srvID, err := CreateServer(conn, CreateServerRequest{Name: "sterling", Hostname: "sterling"})
	if err != nil {
		t.Fatal(err)
	}
	plan := "33333333-3333-4333-8333-333333333333"
	id, err := InsertVM(conn, InsertVMRequest{ServerID: srvID, Image: "ubuntu-2404", MAC: "00:15:5d:00:00:09", PlanID: plan, VCPU: 2, RAMMB: 4096, DiskGB: 40})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec("UPDATE vms SET worker_id = 7, worker_token_id = 41 WHERE id = ?", id); err != nil {
		t.Fatal(err)
	}
	v, err := GetVM(conn, id)
	if err != nil || v.TokenRotation != nil || v.TokenRotatedAt != nil || v.RotatedTokenID != nil {
		t.Fatalf("before a join: %+v %v", v, err)
	}
	pending, tok := "pending", 101
	if err := UpdateVM(conn, id, VMUpdate{TokenRotation: &pending, RotatedTokenID: &tok}); err != nil {
		t.Fatal(err)
	}
	if got, err := GetVMRotatingToToken(conn, 7, 101); err != nil || got.ID != id || *got.WorkerTokenID != 41 {
		t.Fatalf("pending rotation: %+v %v", got, err)
	}
	if _, err := GetVMRotatingToToken(conn, 7, 41); !errors.Is(err, ErrNotFound) {
		t.Errorf("the seed token is not the rotation's: %v", err)
	}
	rotated, at := "rotated", time.Now().UTC().Truncate(time.Second)
	if err := UpdateVM(conn, id, VMUpdate{TokenRotation: &rotated, TokenRotatedAt: &at}); err != nil {
		t.Fatal(err)
	}
	v, _ = GetVM(conn, id)
	if *v.TokenRotation != "rotated" || !v.TokenRotatedAt.Equal(at) || *v.RotatedTokenID != 101 {
		t.Errorf("rotated: %+v", v)
	}
	if _, err := GetVMRotatingToToken(conn, 7, 101); !errors.Is(err, ErrNotFound) {
		t.Errorf("a finished rotation is not found: %v", err)
	}
	if err := UpdateVM(conn, id, VMUpdate{ClearTokenRotation: true}); err != nil {
		t.Fatal(err)
	}
	if v, _ = GetVM(conn, id); v.TokenRotation != nil || v.TokenRotatedAt != nil || v.RotatedTokenID != nil {
		t.Errorf("cleared: %+v", v)
	}
}
