//go:build integration

package routers

import (
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/query"
	_ "github.com/go-sql-driver/mysql"
)

// guardDB points db.DB at a fresh database with migrations 030-033 and the
// few legacy tables the guard reads. LATTICE_TEST_DSN as for query/.
func guardDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("LATTICE_TEST_DSN")
	if dsn == "" {
		t.Skip("LATTICE_TEST_DSN not set")
	}
	admin, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	name := fmt.Sprintf("lattice_it_guard_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec("DROP DATABASE " + name) })
	conn, err := sql.Open("mysql", strings.TrimSuffix(dsn, "/")+"/"+name+"?parseTime=true&loc=UTC")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	for _, s := range []string{
		"CREATE TABLE workers (id INT AUTO_INCREMENT PRIMARY KEY, name VARCHAR(255) NOT NULL, active TINYINT(1) NOT NULL DEFAULT 1)",
		"CREATE TABLE api_tokens (id INT AUTO_INCREMENT PRIMARY KEY)",
		"CREATE TABLE settings (`key` VARCHAR(191) PRIMARY KEY, value TEXT NOT NULL)",
	} {
		if _, err := conn.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"030_servers.sql", "031_server_metrics.sql", "032_vms.sql", "033_agent_vm_controls.sql", "034_server_operations.sql", "035_server_images.sql", "036_server_ops_move.sql", "037_agent_outdated.sql", "038_vm_token_rotation.sql", "039_maint_helper.sql", "040_vm_origin.sql", "041_server_ops_accept_downtime.sql"} {
		b, err := os.ReadFile("../db/migrations/" + f)
		if err != nil {
			t.Fatal(err)
		}
		for pass := 0; pass < 2; pass++ {
			for _, st := range splitSQL(string(b)) {
				if _, err := conn.Exec(st); err != nil {
					t.Fatalf("%s: %v\n%s", f, err, st)
				}
			}
		}
	}
	prev := db.DB
	db.DB = conn
	t.Cleanup(func() { db.DB = prev })
	return conn
}

func splitSQL(file string) []string {
	var lines []string
	for _, l := range strings.Split(file, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(l), "--") {
			lines = append(lines, l)
		}
	}
	var out []string
	for _, s := range strings.Split(strings.Join(lines, "\n"), ";") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func TestAgentGuardWithDB(t *testing.T) {
	conn := guardDB(t)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := conn.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("INSERT INTO api_tokens (id) VALUES (7), (8)")
	srvID, err := query.CreateServer(conn, query.CreateServerRequest{Name: "sterling", Hostname: "sterling"})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := query.GetServerByID(conn, srvID)
	if err != nil || !srv.AgentProvisioningEnabled {
		t.Fatalf("server = %+v %v (agent provisioning must default on per server)", srv, err)
	}
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	g := &AgentControls{Now: func() time.Time { return now }}
	ctx := t.Context()
	ref := "APL-929"
	small := VMSpec{VCPU: 2, RAMMB: 4096, DiskGB: 40}
	create := func(token int) VMGuardRequest {
		return VMGuardRequest{Op: "create", Actor: tokenActor(token, "vms:create"), Spec: &small, Add: small, Image: "ubuntu-2404",
			Ref: &ref, Server: srv, Fit: FIT_FITS, VCPUBudget: 64, RAMBudgetMB: 122880}
	}
	want := func(name string, err error, code string) {
		t.Helper()
		if got := DenialName(err); got != code {
			t.Fatalf("%s: got %q (%v), want %q", name, got, err, code)
		}
	}

	// Kill switch: off by default.
	want("default off", g.Guard(ctx, create(7)), "provisioning_disabled")
	exec("INSERT INTO settings (`key`, value) VALUES ('vm.agent_provisioning_enabled', 'true')")
	if err := query.SetServerAgentProvisioning(conn, srvID, false); err != nil {
		t.Fatal(err)
	}
	srv.AgentProvisioningEnabled = false
	err = g.Guard(ctx, create(7))
	want("server off", err, "provisioning_disabled")
	if err.(*VMError).Data.(map[string]any)["scope"] != "server" {
		t.Errorf("scope = %v", err)
	}
	srv.AgentProvisioningEnabled = true

	// ref required for token creates.
	noRef := create(7)
	noRef.Ref = nil
	want("no ref", g.Guard(ctx, noRef), "ref_required")

	// The first create passes (the ref refusal comes before the rate limit, so this is attempt 1; refused attempts after it count).
	if err := g.Guard(ctx, create(7)); err != nil {
		t.Fatalf("first create: %v", err)
	}
	// Quota counting: one live vm by token 7 fills the default quota.
	exec(`INSERT INTO vms (server_id, name, image, vcpu, ram_mb, disk_gb, mac, status, plan_id, created_by_token_id, online_at)
		VALUES (?, 'a', 'ubuntu-2404', 2, 4096, 40, '00:15:5d:00:00:01', 'online', '11111111-1111-4111-8111-111111111111', 7, ?)`, srvID, now)
	want("quota", g.Guard(ctx, create(7)), "quota_exceeded")
	// A destroyed vm does not count.
	exec("UPDATE vms SET status = 'destroyed' WHERE name = 'a'")
	// Overcommit without allow_overcommit.
	oc := create(7)
	oc.Fit = FIT_FITS_OVERCOMMIT
	want("overcommit", g.Guard(ctx, oc), "host_limit")

	// Rate limit: attempts so far 3 (first create, quota, overcommit).
	want("rate", g.Guard(ctx, create(7)), "rate_limited")
	// Token 8 has its own window.
	// Allowed images.
	if err := query.UpsertVMQuota(conn, query.VMQuota{TokenID: 8, MaxVMs: 1, MaxVCPU: 2, MaxRAMMB: 4096, MaxDiskGB: 40,
		AllowedImages: []string{"debian-12"}}); err != nil {
		t.Fatal(err)
	}
	want("image", g.Guard(ctx, create(8)), "image_not_allowed")
	if err := query.UpsertVMQuota(conn, query.VMQuota{TokenID: 8, MaxVMs: 1, MaxVCPU: 2, MaxRAMMB: 4096, MaxDiskGB: 40}); err != nil {
		t.Fatal(err)
	}

	share := create(8)
	share.VCPUBudget = 4 // 25% = 1 vCPU
	want("host share", g.Guard(ctx, share), "host_limit")

	// Circuit breaker: two agent vms failing to join within the hour.
	for i, mac := range []string{"00:15:5d:00:00:02", "00:15:5d:00:00:03"} {
		exec(`INSERT INTO vms (server_id, name, image, vcpu, ram_mb, disk_gb, mac, status, plan_id, created_by_token_id, failed_at)
			VALUES (?, ?, 'ubuntu-2404', 2, 4096, 40, ?, 'failed', ?, 8, ?)`, srvID, fmt.Sprintf("f%d", i), mac,
			fmt.Sprintf("2222222%d-2222-4222-8222-222222222222", i), now.Add(-time.Duration(10+20*i)*time.Minute))
	}
	err = g.Guard(ctx, create(8))
	want("circuit", err, "circuit_open")
	if until := err.(*VMError).Data.(map[string]any)["until"].(time.Time); !until.Equal(now.Add(30 * time.Minute)) {
		t.Errorf("until = %v", until)
	}
	// Planning is paused too; people are not.
	want("circuit plan", g.Guard(ctx, VMGuardRequest{Op: "plan", Actor: tokenActor(8, "vms:plan"), Spec: &small, Add: small}), "circuit_open")
	if err := g.Guard(ctx, VMGuardRequest{Op: "create", Actor: VMActor{UserID: new(int)}}); err != nil {
		t.Errorf("person blocked: %v", err)
	}
}
