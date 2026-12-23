package routers

import (
	"encoding/json"
	"testing"

	"github.com/aidenappl/lattice-api/socket"
	"github.com/aidenappl/lattice-api/structs"
)

func TestTrackedRefusal(t *testing.T) {
	srv := &structs.Server{ID: 3, WritableModules: json.RawMessage(`["hyperv","agent.update"]`)}
	if reason, _ := TrackedRefusal(srv, socket.HostModuleAgentUpdate, true); reason != "" {
		t.Errorf("writable and connected: %q", reason)
	}
	if reason, _ := TrackedRefusal(srv, socket.HostModuleImagesBuild, true); reason != socket.HostErrModuleNotWritable {
		t.Errorf("images.build not writable: %q", reason)
	}
	if reason, _ := TrackedRefusal(srv, socket.HostModuleAgentUpdate, false); reason != "disconnected" {
		t.Errorf("disconnected: %q", reason)
	}
	srv.WritableModules = nil
	if reason, _ := TrackedRefusal(srv, socket.HostModuleAgentUpdate, true); reason != socket.HostErrModuleNotWritable {
		t.Errorf("no writable_modules: %q", reason)
	}
}

func TestTrackedValidation(t *testing.T) {
	for _, ok := range []string{"", "latest", "v1.2.3"} {
		if !ValidRunnerRef(ok) {
			t.Errorf("runner_ref %q", ok)
		}
	}
	for _, bad := range []string{"main", "1.2.3", "v1.2", "latest; rm"} {
		if ValidRunnerRef(bad) {
			t.Errorf("runner_ref %q accepted", bad)
		}
	}
	if !ValidReleaseVersion("v0.9.12") || ValidReleaseVersion("v1.2.3-rc1") || ValidReleaseVersion("dev") {
		t.Error("ValidReleaseVersion")
	}
	if got := TrackedFailureMessage(socket.HostErrUpdateRolledBack, map[string]any{"reason": "did not connect within 5m"}); got != "update_rolled_back: did not connect within 5m" {
		t.Errorf("message: %q", got)
	}
	if got := TrackedFailureMessage("", nil); got != "failed" {
		t.Errorf("no code: %q", got)
	}
	if len(newTrackedJobID(newUUID())) > 64 {
		t.Error("job ids fit server_operations.job_id (64)")
	}
	for kind, k := range trackedKinds {
		if k.module == "" || k.msgType == "" || k.timeout <= 0 {
			t.Errorf("%s: incomplete %+v", kind, k)
		}
	}
}
