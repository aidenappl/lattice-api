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
	n := 0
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
	}
	if n < 9 {
		t.Errorf("found %d /vms routes, want at least 9", n)
	}
}
