package routers

import (
	"strings"
	"testing"

	"github.com/aidenappl/lattice-api/socket"
	"github.com/aidenappl/lattice-api/structs"
)

// APL-931: lattice-host v0.0.15+ reports maint_helper and
// maint_helper_version in host_capacity; Lattice keeps them on the server.

func TestMaintHelperFromCapacity(t *testing.T) {
	cases := []struct {
		name          string
		c             socket.HostCapacity
		helper, verOK string
	}{
		{"older agent", socket.HostCapacity{}, "", ""},
		{"unknown value", socket.HostCapacity{MaintHelper: "maybe", MaintHelperVersion: "v0.0.15"}, "", ""},
		{"present", socket.HostCapacity{MaintHelper: "present", MaintHelperVersion: " v0.0.15 "}, "present", "v0.0.15"},
		{"present, no version", socket.HostCapacity{MaintHelper: "present"}, "present", ""},
		{"version too long", socket.HostCapacity{MaintHelper: "present", MaintHelperVersion: strings.Repeat("9", 33)}, "present", ""},
		{"missing drops a version", socket.HostCapacity{MaintHelper: "missing", MaintHelperVersion: "v0.0.15"}, "missing", ""},
		{"not needed", socket.HostCapacity{MaintHelper: "not_needed"}, "not_needed", ""},
	}
	for _, tc := range cases {
		h, v := MaintHelperFromCapacity(tc.c)
		if derefStr(h) != tc.helper || derefStr(v) != tc.verOK || (tc.helper == "") != (h == nil) || (tc.verOK == "") != (v == nil) {
			t.Errorf("%s: got %v %v, want %q %q", tc.name, h, v, tc.helper, tc.verOK)
		}
	}
}

func TestMaintHelperOutdated(t *testing.T) {
	srv := func(helper, ver, agent *string) *structs.Server {
		return &structs.Server{MaintHelper: helper, MaintHelperVersion: ver, AgentVersion: agent}
	}
	cases := []struct {
		name string
		s    *structs.Server
		want bool
	}{
		{"same release", srv(sp("present"), sp("v0.0.15"), sp("v0.0.15")), false},
		{"same release, v prefix differs", srv(sp("present"), sp("0.0.15"), sp("v0.0.15")), false},
		{"behind", srv(sp("present"), sp("v0.0.15"), sp("v0.0.16")), true},
		{"ahead (agent rolled back)", srv(sp("present"), sp("v0.0.16"), sp("v0.0.15")), true},
		{"version unreadable", srv(sp("present"), nil, sp("v0.0.16")), true},
		{"dev builds differ", srv(sp("present"), sp("dev-a"), sp("dev-b")), true},
		{"agent version unknown", srv(sp("present"), sp("v0.0.15"), nil), false},
		{"missing", srv(sp("missing"), nil, sp("v0.0.16")), false},
		{"not needed", srv(sp("not_needed"), nil, sp("v0.0.16")), false},
		{"older agent", srv(nil, nil, sp("v0.0.14")), false},
	}
	for _, tc := range cases {
		if got := MaintHelperOutdated(tc.s); got != tc.want {
			t.Errorf("%s: MaintHelperOutdated = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A patch or rearm run on a host whose agent can't run windows.* steps
// would drain its workers and then fail at updates_install: the plan blocks.
func TestPlanBlocksWithoutMaintHelper(t *testing.T) {
	for _, kind := range []string{OP_PATCH, OP_REARM} {
		in := planFixture()
		in.Kind = kind
		in.Licence = &socket.HostLicence{Name: "Eval", Eval: true, RearmsRemaining: ip(3)}
		in.Server.MaintHelper = sp(socket.MaintHelperMissing)
		p := BuildServerOpPlan(in)
		if p.Ready || !strings.Contains(strings.Join(p.Blockers, "|"), "maint_helper_missing") ||
			!strings.Contains(strings.Join(p.Blockers, "|"), "service install-helper") {
			t.Errorf("%s: a missing helper blocks: ready=%v %v", kind, p.Ready, p.Blockers)
		}
		if derefStr(p.MaintHelper) != "missing" {
			t.Errorf("%s: plan maint_helper %v", kind, p.MaintHelper)
		}
		if RunRefusal(p, true) == "" {
			t.Errorf("%s: the run is refused even with ack", kind)
		}
	}
	for _, h := range []*string{nil, sp("present"), sp("not_needed")} {
		in := planFixture()
		in.Server.MaintHelper = h
		if p := BuildServerOpPlan(in); len(p.Blockers) != 0 || len(p.Warnings) != 0 {
			t.Errorf("maint_helper %v: blockers %v warnings %v", h, p.Blockers, p.Warnings)
		}
	}
}

func TestPlanWarnsOnOutdatedMaintHelper(t *testing.T) {
	in := planFixture()
	in.Server.AgentVersion = sp("v0.0.16")
	in.Server.MaintHelper = sp("present")
	in.Server.MaintHelperVersion = sp("v0.0.15")
	p := BuildServerOpPlan(in)
	if len(p.Blockers) != 0 || !p.Ready {
		t.Errorf("an outdated helper does not block: %v", p.Blockers)
	}
	if len(p.Warnings) != 1 || !strings.Contains(p.Warnings[0], "v0.0.15") || !strings.Contains(p.Warnings[0], "v0.0.16") {
		t.Errorf("warnings: %v", p.Warnings)
	}
}

func TestMaintHelperJobErrorsAndRefusal(t *testing.T) {
	s := &ServerOps{}
	r := &opRun{report: map[string]any{}}
	_, err := s.installResult(r, socket.HostJobStatus{Status: "failed", Error: socket.HostErrMaintHelperMissing}, nil)
	if err == nil || !strings.Contains(err.Error(), "maint_helper_missing") || !strings.Contains(err.Error(), "install-helper") {
		t.Errorf("updates_install failing maint_helper_missing names the fix: %v", err)
	}
	if HostJobErrorText("0x80240022") != "0x80240022" {
		t.Error("other host errors pass through")
	}

	ve := MaintHelperMissingError([]map[string]any{{"server_id": 1, "name": "sterling"}}, map[string]any{"sterling": "x"}, true)
	if ve.Status != 409 || ve.Code != 4114 || DenialName(ve) != "maint_helper_missing" {
		t.Errorf("refusal: %+v", ve)
	}
	data := ve.Data.(map[string]any)
	if data["refusals"] == nil || data["servers"] == nil || data["move_stateless"] != true {
		t.Errorf("refusal data: %+v", data)
	}
}
