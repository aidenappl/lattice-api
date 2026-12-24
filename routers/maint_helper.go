package routers

import (
	"strings"

	"github.com/aidenappl/lattice-api/socket"
	"github.com/aidenappl/lattice-api/structs"
)

// The SYSTEM maintenance helper (APL-931, lattice-host v0.0.15+). An agent
// that runs as NT SERVICE\LatticeHost is not an administrator, so Windows
// Update, slmgr and shutdown refuse it; lattice-host runs those steps through
// the LatticeHostMaint scheduled task (SYSTEM) instead. host_capacity reports
// whether it can (maint_helper) and the release of the helper's protected
// copy (maint_helper_version); both are kept on servers.

// ErrCodeMaintHelperMissing: a patch or rearm run on a server whose
// maint_helper is missing (data.code "maint_helper_missing"). People only.
const ErrCodeMaintHelperMissing = 4114

// MaintHelperInstallHint is what fixes a missing helper.
const MaintHelperInstallHint = "run `lattice-host.exe service install-helper` as an administrator on the host (or re-run the Lattice install script)"

// maintHelperMaxVersion bounds servers.maint_helper_version.
const maintHelperMaxVersion = 32

// MaintHelperFromCapacity is servers.maint_helper and maint_helper_version
// from host_capacity: nil when not reported (older agents) or not one of the
// known values; the version only while the helper is present.
func MaintHelperFromCapacity(c socket.HostCapacity) (helper, version *string) {
	switch c.MaintHelper {
	case socket.MaintHelperNotNeeded, socket.MaintHelperPresent, socket.MaintHelperMissing:
		h := c.MaintHelper
		helper = &h
	default:
		return nil, nil
	}
	if v := strings.TrimSpace(c.MaintHelperVersion); v != "" && *helper == socket.MaintHelperPresent && len(v) <= maintHelperMaxVersion {
		version = &v
	}
	return helper, version
}

// MaintHelperMissing reports whether the server's windows.* maintenance
// cannot run: not elevated and no SYSTEM helper. Unknown (an agent older
// than v0.0.15) is not missing.
func MaintHelperMissing(s *structs.Server) bool {
	return s.MaintHelper != nil && *s.MaintHelper == socket.MaintHelperMissing
}

// MaintHelperOutdated reports whether a present helper's protected copy is
// not the agent's release (an unreadable version counts). The agent updates
// the copy (helper_update) a minute after it starts; one that stays behind
// failed to (lattice-host's log says why). Unknown agent versions are not
// outdated.
func MaintHelperOutdated(s *structs.Server) bool {
	if s.MaintHelper == nil || *s.MaintHelper != socket.MaintHelperPresent || s.AgentVersion == nil || *s.AgentVersion == "" {
		return false
	}
	if s.MaintHelperVersion == nil {
		return true
	}
	if c, ok := CompareVersions(*s.MaintHelperVersion, *s.AgentVersion); ok {
		return c != 0
	}
	return *s.MaintHelperVersion != *s.AgentVersion
}

// maintHelperOutdatedWarning is the plan warning for an outdated helper.
func maintHelperOutdatedWarning(s *structs.Server) string {
	have := "unknown"
	if s.MaintHelperVersion != nil {
		have = *s.MaintHelperVersion
	}
	return "the SYSTEM maintenance helper is " + have + " but the agent is " + derefStr(s.AgentVersion) +
		": the agent updates it after it restarts; if it stays behind, " + MaintHelperInstallHint
}

// HostJobErrorText is a failed maintenance job's error for a step failure,
// with the fix for a missing helper.
func HostJobErrorText(code string) string {
	if code == socket.HostErrMaintHelperMissing {
		return code + " (the host's SYSTEM maintenance helper is not installed: " + MaintHelperInstallHint + ")"
	}
	return code
}

// MaintHelperMissingError is the 4114 refusal for a run on servers without
// the helper. refusals and move are the run's usual 409 data.
func MaintHelperMissingError(servers []map[string]any, refusals map[string]any, move bool) *VMError {
	return AgentDenied(409, ErrCodeMaintHelperMissing, "maint_helper_missing",
		"the run is refused: the SYSTEM maintenance helper is missing; "+MaintHelperInstallHint,
		map[string]any{"servers": servers, "refusals": refusals, "move_stateless": move})
}
