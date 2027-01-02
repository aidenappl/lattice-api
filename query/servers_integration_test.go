//go:build integration

package query

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aidenappl/lattice-api/structs"
)

// serversDB is a fresh database with a minimal workers table and migration 030
// applied twice (it must be re-runnable). LATTICE_TEST_DSN as for
// log_scope_integration_test.go.
func serversDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv(testDSNEnv)
	if dsn == "" {
		t.Skipf("%s not set", testDSNEnv)
	}
	admin, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	name := fmt.Sprintf("lattice_it_srv_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec("DROP DATABASE " + name) })
	conn, err := sql.Open("mysql", strings.TrimSuffix(dsn, "/")+"/"+name+"?parseTime=true&loc=UTC")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := conn.Exec(`CREATE TABLE workers (id INT AUTO_INCREMENT PRIMARY KEY, name VARCHAR(255) NOT NULL, active TINYINT(1) NOT NULL DEFAULT 1)`); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"030_servers.sql", "031_server_metrics.sql", "032_vms.sql", "033_agent_vm_controls.sql", "034_server_operations.sql", "035_server_images.sql", "036_server_ops_move.sql", "037_agent_outdated.sql", "038_vm_token_rotation.sql", "039_maint_helper.sql", "040_vm_origin.sql", "041_server_ops_accept_downtime.sql"} {
		mig, err := os.ReadFile("../db/migrations/" + file)
		if err != nil {
			t.Fatal(err)
		}
		for pass := 0; pass < 2; pass++ {
			for _, s := range sqlStatements(string(mig)) {
				if _, err := conn.Exec(s); err != nil {
					t.Fatalf("%s pass %d: %v\n%s", file, pass, err, s)
				}
			}
		}
	}
	return conn
}

func TestServersJoinAndTokens(t *testing.T) {
	conn := serversDB(t)
	now := time.Now().UTC()

	if err := CreateHostJoinToken(conn, "join-ok", nil, now.Add(30*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := CreateHostJoinToken(conn, "join-expired", nil, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if ok, _ := HostJoinTokenUsable(conn, "join-expired", now); ok {
		t.Error("expired token reported usable")
	}
	if ok, _ := HostJoinTokenUsable(conn, "join-ok", now); !ok {
		t.Fatal("fresh token not usable")
	}

	// Two concurrent consumes of one token: exactly one wins.
	var wg sync.WaitGroup
	wins := make(chan bool, 2)
	for i := 1; i <= 2; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			ok, err := ConsumeHostJoinToken(conn, "join-ok", id, now)
			if err != nil {
				t.Error(err)
			}
			wins <- ok
		}(i)
	}
	wg.Wait()
	close(wins)
	n := 0
	for w := range wins {
		if w {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d consumes won, want 1", n)
	}
	if ok, _ := HostJoinTokenUsable(conn, "join-ok", now); ok {
		t.Error("used token still usable")
	}

	id, err := CreateServer(conn, CreateServerRequest{Name: "hv01", Hostname: "hv01", OSFamily: "windows"})
	if err != nil || id == 0 {
		t.Fatalf("CreateServer = %d, %v", id, err)
	}
	if err := CreateHostToken(conn, id, "host-hash"); err != nil {
		t.Fatal(err)
	}
	ht, err := GetActiveHostTokenByHash(conn, "host-hash")
	if err != nil || ht.ServerID != id {
		t.Fatalf("GetActiveHostTokenByHash = %+v, %v", ht, err)
	}
	if err := TouchHostToken(conn, ht.ID); err != nil {
		t.Fatal(err)
	}

	s, err := GetServerByID(conn, id)
	if err != nil {
		t.Fatal(err)
	}
	if s.CPUOvercommitRatio != 4 || s.RAMReserveMB != 6144 || s.Status != structs.SERVER_STATUS_OFFLINE {
		t.Errorf("defaults = ratio %v reserve %d status %s", s.CPUOvercommitRatio, s.RAMReserveMB, s.Status)
	}

	if err := RegisterServer(conn, id, ServerRegistration{Hostname: "HV01", OSVersion: "Windows Server 2025", UBR: 2033,
		Capabilities: []string{"hyperv"}, WritableModules: nil}); err != nil {
		t.Fatal(err)
	}
	s, _ = GetServerByID(conn, id)
	if s.Status != structs.SERVER_STATUS_ONLINE || s.Hostname != "HV01" || s.UBR == nil || *s.UBR != 2033 ||
		string(s.WritableModules) != "[]" {
		t.Errorf("after register = %+v (writable %s)", s, s.WritableModules)
	}

	ratio, empty := 2.5, ""
	if err := UpdateServer(conn, id, UpdateServerRequest{CPUOvercommitRatio: &ratio, VMVSwitch: &empty}); err != nil {
		t.Fatal(err)
	}
	if err := UpdateServer(conn, id, UpdateServerRequest{}); err != ErrNoChanges {
		t.Errorf("empty update err = %v, want ErrNoChanges", err)
	}

	// Delete revokes the token and hides the server.
	if err := DeleteServer(conn, id); err != nil {
		t.Fatal(err)
	}
	if _, err := GetActiveHostTokenByHash(conn, "host-hash"); err != ErrNotFound {
		t.Errorf("token after delete err = %v, want ErrNotFound", err)
	}
	if _, err := GetServerByID(conn, id); err != ErrNotFound {
		t.Errorf("server after delete err = %v, want ErrNotFound", err)
	}
}

func TestServersSnapshotsAndReports(t *testing.T) {
	conn := serversDB(t)
	now := time.Now().UTC().Truncate(time.Second)
	id, err := CreateServer(conn, CreateServerRequest{Name: "hv02", Hostname: "hv02"})
	if err != nil {
		t.Fatal(err)
	}

	for _, v := range []string{`{"logical_processors":8}`, `{"logical_processors":16}`} {
		if err := UpsertServerCapacity(conn, id, json.RawMessage(v), now); err != nil {
			t.Fatal(err)
		}
	}
	snap, err := GetServerCapacity(conn, id)
	if err != nil || !strings.Contains(string(snap.Data), "16") {
		t.Fatalf("capacity = %+v, %v", snap, err)
	}
	if _, err := GetServerInventory(conn, id); err != ErrNotFound {
		t.Errorf("missing inventory err = %v, want ErrNotFound", err)
	}

	sum := "low"
	checks := []structs.ServerHealthCheck{{Key: "disk_c", Status: "warn", Summary: &sum, Evidence: json.RawMessage(`{"x":1}`), ObservedAt: now},
		{Key: "wsus", Status: "ok", ObservedAt: now}}
	if err := UpsertServerHealthChecks(conn, id, checks); err != nil {
		t.Fatal(err)
	}
	checks[0].Status = "crit"
	if err := UpsertServerHealthChecks(conn, id, checks[:1]); err != nil {
		t.Fatal(err)
	}
	got, err := ListServerHealthChecks(conn, id)
	if err != nil || len(got) != 2 || got[0].Status != "crit" || got[1].Evidence != nil {
		t.Fatalf("health = %+v, %v", got, err)
	}

	title := "KB"
	inst := now.Add(-24 * time.Hour)
	hres := "0x1"
	pending := []structs.ServerUpdate{{UpdateID: "KB1", Title: &title, RebootRequired: true}, {UpdateID: "KB2"}}
	history := []structs.ServerUpdate{{UpdateID: "KB0", State: structs.UPDATE_STATE_FAILED, HResult: &hres, InstalledAt: &inst}}
	for pass := 0; pass < 2; pass++ { // a repeated report must not duplicate history
		if err := ReplaceServerUpdates(conn, id, "windows_update", pending, history); err != nil {
			t.Fatal(err)
		}
	}
	if err := ReplaceServerUpdates(conn, id, "windows_update", pending[:1], history); err != nil {
		t.Fatal(err)
	}
	ups, err := ListServerUpdates(conn, id)
	if err != nil {
		t.Fatal(err)
	}
	var p, h int
	for _, u := range ups {
		if u.State == structs.UPDATE_STATE_PENDING {
			p++
		} else {
			h++
		}
	}
	if p != 1 || h != 1 || ups[0].State != structs.UPDATE_STATE_PENDING {
		t.Errorf("updates = %d pending, %d history (first %s), want 1/1 pending first", p, h, ups[0].State)
	}

	st := structs.ServerUpdateStatus{CheckedAt: &now, CheckOK: true, RebootPending: true, RebootReasons: json.RawMessage(`["cbs"]`)}
	for pass := 0; pass < 2; pass++ {
		if err := UpsertServerUpdateStatus(conn, id, st); err != nil {
			t.Fatal(err)
		}
	}
	gs, err := GetServerUpdateStatus(conn, id)
	if err != nil || !gs.RebootPending || string(gs.RebootReasons) != `["cbs"]` || gs.Licence != nil {
		t.Fatalf("update status = %+v, %v", gs, err)
	}

	lvm := 3
	vms := []structs.ServerVM{{HVID: "g1", Name: "a", VCPUs: 4, StartupMB: 4096, LatticeVMID: &lvm, Managed: true,
		IPs: []string{"10.15.10.50"}, MACs: []string{"00:15:5d:0a:0b:0c"}}, {HVID: "g2", Name: "b"}, {HVID: "g3", Name: "c", IPs: []string{}}}
	if err := ReplaceServerVMs(conn, id, vms, now); err != nil {
		t.Fatal(err)
	}
	// APL-1369: ips/macs round-trip; not reported stays nil, reported-empty stays [].
	all, err := ListServerVMs(conn, id)
	if err != nil || len(all) != 3 {
		t.Fatalf("vms = %+v, %v", all, err)
	}
	for _, v := range all {
		switch v.HVID {
		case "g1":
			if len(v.IPs) != 1 || v.IPs[0] != "10.15.10.50" || len(v.MACs) != 1 || v.MACs[0] != "00:15:5d:0a:0b:0c" {
				t.Errorf("g1 ips/macs = %v %v", v.IPs, v.MACs)
			}
		case "g2":
			if v.IPs != nil || v.MACs != nil {
				t.Errorf("g2 not reported = %v %v", v.IPs, v.MACs)
			}
		case "g3":
			if v.IPs == nil || len(v.IPs) != 0 {
				t.Errorf("g3 reported empty = %#v", v.IPs)
			}
		}
	}
	if err := ReplaceServerVMs(conn, id, vms[:1], now); err != nil {
		t.Fatal(err)
	}
	gv, err := ListServerVMs(conn, id)
	if err != nil || len(gv) != 1 || !gv[0].Managed || *gv[0].LatticeVMID != 3 {
		t.Fatalf("vms = %+v, %v", gv, err)
	}
}
