package main

import (
	"os"
	"strings"
	"testing"
)

// TestVMRoutesAreScopeGated: DualAuth defers every /admin/vms path to
// RequireVMScope, so a /vms route without it would let any API token
// through (APL-929). Host-silencing routes are session-only.
func TestVMRoutesAreScopeGated(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	n, patch, adopt := 0, 0, 0
	for _, line := range strings.Split(string(src), "\n") {
		if strings.Contains(line, `HandleFunc("/vms`) {
			n++
			if !strings.Contains(line, "middleware.RequireVMScope(") {
				t.Errorf("/vms route without RequireVMScope: %s", strings.TrimSpace(line))
			}
		}
		for _, h := range []string{"HandleCreateServerSnooze", "HandleDeleteServerSnooze", "HandleSetServerMaintenance",
			"HandleSetAgentProvisioning", "HandleSetServerAgentProvisioning", "HandleSetVMQuota"} {
			if strings.Contains(line, "."+h+")") && !strings.Contains(line, "RequireSession") {
				t.Errorf("%s is not session-only: %s", h, strings.TrimSpace(line))
			}
		}
		// APL-931: patching, rebooting and rearming a host is session admin only.
		// APL-1024: so is replacing its agent or building an image on it.
		for _, h := range []string{"HandlePlanRollingPatch", "HandleRunRollingPatch", "HandlePlanPatch", "HandleRunPatch",
			"HandlePlanRearm", "HandleRunRearm", "HandleAgentUpdate", "HandleImageBuild"} {
			if strings.Contains(line, "."+h+")") {
				patch++
				if !strings.Contains(line, "middleware.RequireSessionAdmin(") {
					t.Errorf("%s is not session-admin only: %s", h, strings.TrimSpace(line))
				}
			}
		}
		// APL-1369: adopting or releasing a VM Lattice didn't build is session admin only.
		for _, h := range []string{"HandleAdoptVM", "HandleReleaseVM"} {
			if strings.Contains(line, "."+h+")") {
				adopt++
				if !strings.Contains(line, "middleware.RequireSessionAdmin(") {
					t.Errorf("%s is not session-admin only: %s", h, strings.TrimSpace(line))
				}
			}
		}
	}
	// APL-1232: the managed-database query route needs db:query on scoped tokens, behind RequireAdmin.
	if !strings.Contains(string(src), "middleware.RequireAdmin(middleware.RequireDBQueryScope(routers.HandleQueryDatabase))") {
		t.Error("the database query route is not wrapped in RequireAdmin(RequireDBQueryScope(...))")
	}
	// APL-1232: the routes returning a database password need db:credentials on scoped tokens.
	for _, want := range []string{
		"middleware.RequireAdmin(middleware.RequireTokenScope(middleware.ScopeDBCredentials, app.databaseHandler.HandleGetDatabaseCredentials))",
		"middleware.RequireAdmin(middleware.RequireTokenScope(middleware.ScopeDBCredentials, app.databaseHandler.HandleRevealDatabaseCredentials))",
		"middleware.RequireEditor(middleware.RequireTokenScope(middleware.ScopeDBCredentials, app.databaseHandler.HandleOpenDatabaseConsole))",
	} {
		if !strings.Contains(string(src), want) {
			t.Errorf("not wired: %s", want)
		}
	}
	for _, line := range strings.Split(string(src), "\n") {
		for _, h := range []string{"HandleGetDatabaseCredentials", "HandleRevealDatabaseCredentials", "HandleOpenDatabaseConsole"} {
			if strings.Contains(line, "."+h+")") && !strings.Contains(line, "middleware.ScopeDBCredentials") {
				t.Errorf("%s without db:credentials: %s", h, strings.TrimSpace(line))
			}
		}
	}
	if adopt != 2 {
		t.Errorf("found %d adopt/release routes, want 2", adopt)
	}
	if patch != 8 {
		t.Errorf("found %d patch/rearm/agent-update/image-build routes, want 8", patch)
	}
	if n < 9 {
		t.Errorf("found %d /vms routes, want at least 9", n)
	}
}
