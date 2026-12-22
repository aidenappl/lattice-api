package routers

import (
	"os"
	"strings"
	"testing"
)

// install/host.ps1 is served at /install/host (APL-923). Its asset names, CLI
// calls and their order are a contract with lattice-host (umber-walrus,
// lattice-host#1): the service account only exists after `service install`,
// so groups and the ProgramData ACL go between install and start.
func TestInstallHostScriptContract(t *testing.T) {
	raw, err := os.ReadFile("../install/host.ps1")
	if err != nil {
		t.Fatalf("read install/host.ps1: %v", err)
	}
	script := string(raw)

	for _, want := range []string{
		"'lattice-host_windows_amd64.exe'",
		"$Asset.sha256",
		"releases/latest/download",
		"Get-FileHash -Algorithm SHA256",
		"service install --no-start",
		"'NT SERVICE\\LatticeHost'",
		"S-1-5-32-578", // Hyper-V Administrators
		"S-1-5-32-558", // Performance Monitor Users
		"S-1-5-32-573", // Event Log Readers
		"/inheritance:r",
		"$ErrorActionPreference = 'Stop'",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("install/host.ps1 is missing %q", want)
		}
	}
	if strings.Contains(script, "api.github.com") {
		t.Error("install/host.ps1 must not call the GitHub API (unauthenticated rate limit)")
	}

	order := []string{"Get-FileHash", "join --api", "service install --no-start", "Add-LocalGroupMember", "icacls.exe", "service start"}
	last := -1
	for _, step := range order {
		i := strings.Index(script, step)
		if i < 0 {
			t.Fatalf("install/host.ps1 is missing step %q", step)
		}
		if i < last {
			t.Errorf("step %q is out of order; want %v", step, order)
		}
		last = i
	}
}
