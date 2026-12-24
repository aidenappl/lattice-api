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
	// Sterling (APL-931): /T with /inheritance:r left join's files with an
	// empty DACL. The ACL goes on the directory; the files reset to inherit;
	// the installer checks the service stays up.
	for _, line := range strings.Split(script, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "#") && strings.Contains(line, "/inheritance:r") && strings.Contains(line, " /T") {
			t.Errorf("install/host.ps1 applies /inheritance:r recursively (/T): %s", strings.TrimSpace(line))
		}
	}
	for _, want := range []string{`"$DataDir\*" /reset /T`, "Get-Service -Name 'LatticeHost'", "-ne 'Running'"} {
		if !strings.Contains(script, want) {
			t.Errorf("install/host.ps1 is missing %q", want)
		}
	}
	if strings.Index(script, "/reset /T") > strings.Index(script, "service start") {
		t.Error("install/host.ps1 must reset the files' ACLs before starting the service")
	}
	// Domain controllers (Waterfall): LocalSystem, no local groups, no
	// LatticeHost ACE; everything else keeps the virtual account.
	for _, want := range []string{
		"(Get-CimInstance Win32_ComputerSystem).DomainRole -ge 4",
		"service install --no-start --account LocalSystem",
		"sc.exe config LatticeHost obj= LocalSystem",
		"if (-not $IsDomainController) { $Grants += \"${ServiceAccount}:(OI)(CI)M\" }",
		"domain controller: the agent runs as LocalSystem",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("install/host.ps1 is missing the domain-controller path %q", want)
		}
	}
	if strings.Index(script, "$IsDomainController = ") > strings.Index(script, "service install") {
		t.Error("install/host.ps1 must detect a domain controller before installing the service")
	}
	if !strings.Contains(script, "if ($IsDomainController) {\n    # LocalSystem already reads") {
		t.Error("install/host.ps1 must skip the local-group step on a domain controller")
	}
	// Re-install (APL-927): stop the right service, wait for the process to
	// release the exe, kill leftovers, all before the copy.
	if strings.Contains(script, "-Name 'lattice-host' -E") && strings.Contains(script, "Get-Service -Name 'lattice-host'") {
		t.Error("install/host.ps1 looks up the service as lattice-host; it is registered as LatticeHost")
	}
	copyAt := strings.Index(script, "Copy-Item -Force -Path $TmpExe")
	for _, want := range []string{
		"Get-Service -Name 'LatticeHost'",
		"Get-Process -Name 'lattice-host' -ErrorAction SilentlyContinue | Wait-Process -Timeout 30",
		"Get-Process -Name 'lattice-host' -ErrorAction SilentlyContinue | Stop-Process -Force",
	} {
		i := strings.Index(script, want)
		if i < 0 {
			t.Errorf("install/host.ps1 is missing %q", want)
		} else if copyAt >= 0 && i > copyAt {
			t.Errorf("install/host.ps1 must run %q before copying the exe", want)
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

	// APL-1024: host_update needs restart-on-failure recovery (also on a re-run,
	// where service install is skipped) and, for the virtual account, modify
	// on the install dir, granted once the account exists (after service
	// install) and never on a DC (LocalSystem).
	for _, want := range []string{
		"sc.exe failure LatticeHost reset= 86400 actions= restart/10000/restart/30000/restart/60000",
		"sc.exe failureflag LatticeHost 1",
		"\"${ServiceAccount}:(OI)(CI)M\" /Q",
		"elseif (-not $ServiceExists) {",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("install/host.ps1 is missing %q", want)
		}
	}
	// APL-931: the SYSTEM maintenance helper. A fresh install registers it in
	// service install; every run (re-runs too) runs service install-helper
	// after the ProgramData ACL reset, which would otherwise leave the maint
	// directory writable by the service account (the helper then refuses
	// everything), and before the service starts, never on a DC, and only
	// warns on failure (the service must still start).
	helper := strings.Index(script, "& $ExePath service install-helper")
	if helper < 0 {
		t.Fatal("install/host.ps1 must run service install-helper")
	}
	if helper < strings.Index(script, `"$DataDir\*" /reset /T`) || helper > strings.Index(script, "& $ExePath service start") {
		t.Error("install/host.ps1 must run service install-helper after the ProgramData ACL reset and before service start")
	}
	if !strings.Contains(script[max(helper-200, 0):helper], "if (-not $IsDomainController) {") {
		t.Error("install/host.ps1 must not install the maintenance helper on a domain controller")
	}
	after := script[helper:]
	if end := strings.Index(after, "\n}\n"); end > 0 {
		after = after[:end]
	}
	if strings.Contains(after, "Fail ") || !strings.Contains(after, "warning: the maintenance helper could not be installed") {
		t.Error("install/host.ps1 must warn, not fail, when service install-helper fails")
	}

	grant := strings.Index(script, "icacls.exe $InstallDir")
	if grant < 0 || grant < strings.Index(script, "service install --no-start") || grant > strings.Index(script, "service start") {
		t.Error("install/host.ps1 must grant the install dir after service install and before service start")
	}
	if !strings.Contains(script[max(grant-200, 0):max(grant, 0)], "if (-not $IsDomainController) {") {
		t.Error("install/host.ps1 must not grant the virtual account on a domain controller")
	}
}
