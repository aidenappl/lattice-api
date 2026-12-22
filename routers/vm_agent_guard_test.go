package routers

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/structs"
)

func tokenActor(id int, scopes string) VMActor {
	return VMActor{TokenID: &id, IsToken: true, Scopes: scopes}
}

// Scope and ownership are decided before any database read.
func TestAgentGuardScopeAndOwnership(t *testing.T) {
	g := &AgentControls{}
	ctx := context.Background()
	own, other := 7, 8
	mine := &structs.VM{ID: 1, CreatedByTokenID: &own}
	theirs := &structs.VM{ID: 2, CreatedByTokenID: &other}
	human := &structs.VM{ID: 3}
	cases := []struct {
		name string
		req  VMGuardRequest
		code string
	}{
		{"nil-scope token cannot plan", VMGuardRequest{Op: "plan", Actor: tokenActor(own, "")}, "scope_missing"},
		{"admin-scope token cannot create", VMGuardRequest{Op: "create", Actor: tokenActor(own, "admin,write")}, "scope_missing"},
		{"plan scope cannot create", VMGuardRequest{Op: "create", Actor: tokenActor(own, "vms:plan")}, "scope_missing"},
		{"destroy:own cannot stop", VMGuardRequest{Op: "stop", Actor: tokenActor(own, "vms:destroy:own"), VM: mine}, "scope_missing"},
		{"destroy someone else's", VMGuardRequest{Op: "destroy", Actor: tokenActor(own, "vms:destroy:own"), VM: theirs}, "not_owner"},
		{"destroy a person's vm", VMGuardRequest{Op: "destroy", Actor: tokenActor(own, "vms:create"), VM: human}, "not_owner"},
		{"resize someone else's", VMGuardRequest{Op: "resize", Actor: tokenActor(own, "vms:create"), VM: theirs}, "not_owner"},
	}
	for _, c := range cases {
		err := g.Guard(ctx, c.req)
		if got := DenialName(err); got != c.code {
			t.Errorf("%s: got %q (%v), want %s", c.name, got, err, c.code)
		}
	}
	// Destroying its own VM needs no database read.
	if err := g.Guard(ctx, VMGuardRequest{Op: "destroy", Actor: tokenActor(own, "vms:destroy:own"), VM: mine}); err != nil {
		t.Errorf("own destroy: %v", err)
	}
	// People are not limited here.
	if err := g.Guard(ctx, VMGuardRequest{Op: "create", Actor: VMActor{}}); err != nil {
		t.Errorf("person: %v", err)
	}
}

func TestQuotaExceeded(t *testing.T) {
	q := query.DefaultVMQuota(1)
	if err := QuotaExceeded(q, query.VMUsage{}, 1, VMSpec{VCPU: 2, RAMMB: 4096, DiskGB: 40}); err != nil {
		t.Errorf("default quota refused the S-ish vm: %v", err)
	}
	err := QuotaExceeded(q, query.VMUsage{VMs: 1, VCPU: 2, RAMMB: 4096, DiskGB: 40}, 1, VMSpec{VCPU: 1, RAMMB: 1024, DiskGB: 20})
	if DenialName(err) != "quota_exceeded" {
		t.Fatalf("second vm = %v", err)
	}
	data := err.Data.(map[string]any)
	rem := data["remaining"].(map[string]any)
	if rem["vms"] != 0 || rem["vcpu"] != 0 || strings.Join(data["exceeded"].([]string), ",") != "vms,vcpu,ram_mb,disk_gb" {
		t.Errorf("data = %+v", data)
	}
	// Resize: no new vm, growth only.
	if err := QuotaExceeded(q, query.VMUsage{VMs: 1, VCPU: 1, RAMMB: 2048, DiskGB: 40}, 0, VMSpec{VCPU: 1, RAMMB: 2048}); err != nil {
		t.Errorf("resize within quota: %v", err)
	}
}

func TestHostShareExceeded(t *testing.T) {
	// 64 vCPU budget, 120 GB RAM budget, share 0.25 → 16 vCPU, 30720 MB.
	if err := HostShareExceeded(0.25, 64, 122880, query.VMUsage{VCPU: 12, RAMMB: 24576}, VMSpec{VCPU: 4, RAMMB: 6144}); err != nil {
		t.Errorf("at the limit: %v", err)
	}
	err := HostShareExceeded(0.25, 64, 122880, query.VMUsage{VCPU: 12, RAMMB: 24576}, VMSpec{VCPU: 5, RAMMB: 8192})
	if DenialName(err) != "host_limit" || strings.Join(err.Data.(map[string]any)["exceeded"].([]string), ",") != "vcpu,ram_mb" {
		t.Errorf("over = %v", err)
	}
	if DenialName(HostShareExceeded(0, 64, 122880, query.VMUsage{}, VMSpec{VCPU: 1, RAMMB: 1024})) != "host_limit" {
		t.Error("share 0 should refuse everything")
	}
}

func TestRateLimitedAndCircuit(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	two := []time.Time{now.Add(-50 * time.Minute), now.Add(-10 * time.Minute)}
	if _, limited := RateLimited(two, now); limited {
		t.Error("2 attempts limited")
	}
	three := append(two, now.Add(-time.Minute))
	retry, limited := RateLimited(three, now)
	if !limited || retry != 600 {
		t.Errorf("3 attempts = %d %v, want 600 true", retry, limited)
	}
	if _, open := CircuitState([]time.Time{now.Add(-5 * time.Minute)}); open {
		t.Error("one failure opened the circuit")
	}
	until, open := CircuitState([]time.Time{now.Add(-5 * time.Minute), now.Add(-40 * time.Minute)})
	if !open || !until.Equal(now.Add(20*time.Minute)) {
		t.Errorf("circuit = %v %v", until, open)
	}
}

func TestSanitizeAgentSessionAndDenialName(t *testing.T) {
	if got := SanitizeAgentSession("  pi/coral-marmot:run86 \x00\n<script>"); got != "pi/coral-marmot:run86script" {
		t.Errorf("sanitized = %q", got)
	}
	if got := SanitizeAgentSession(strings.Repeat("a", 300)); len(got) != 128 {
		t.Errorf("len = %d", len(got))
	}
	if DenialName(vmErr(409, "x")) != "" || DenialName(nil) != "" {
		t.Error("non-agent errors named")
	}
	if DenialName(AgentDenied(410, ErrCodePlanExpired, "plan_expired", "x", nil)) != "plan_expired" {
		t.Error("plan_expired not named")
	}
}
