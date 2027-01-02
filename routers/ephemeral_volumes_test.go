package routers

import (
	"slices"
	"strings"
	"testing"

	"github.com/aidenappl/lattice-api/structs"
)

func TestIsDefaultEphemeralTarget(t *testing.T) {
	for target, want := range map[string]bool{
		"/var/lib/monitor-spool":  true,
		"/var/lib/monitor-spool/": true,
		"/app/spool":              true,
		"/app/.next/cache":        true,
		"/srv/web/.next/cache/":   true,
		"/.next/cache":            true,
		"/var/lib/monitor":        false,
		"/app/spool/sub":          false,
		"/app/.next":              false,
		"/var/cache/sites":        false,
		"app/spool":               false,
		"":                        false,
	} {
		if got := IsDefaultEphemeralTarget(target); got != want {
			t.Errorf("IsDefaultEphemeralTarget(%q) = %v, want %v", target, got, want)
		}
	}
}

func TestClassifyStackVolumes(t *testing.T) {
	cases := []struct {
		name      string
		compose   string
		ephemeral []string
		blockers  []string // substrings, one per blocker, in order
	}{
		{"no volumes", "services:\n  web:\n    image: nginx\n", nil, nil},
		{"forta: one spool by the default rule",
			"services:\n  forta:\n    image: x\n    volumes:\n      - forta-monitor-spool:/var/lib/monitor-spool\nvolumes:\n  forta-monitor-spool:\n",
			[]string{"forta-monitor-spool"}, nil},
		{"hillview api: five spools",
			"services:\n  a:\n    volumes: [a-spool:/var/lib/monitor-spool]\n  b:\n    volumes: [b-spool:/var/lib/monitor-spool]\n  c:\n    volumes: [c-spool:/var/lib/monitor-spool]\n  d:\n    volumes: [d-spool:/var/lib/monitor-spool]\n  e:\n    volumes: [e-spool:/var/lib/monitor-spool]\nvolumes:\n  a-spool:\n  b-spool:\n  c-spool:\n  d-spool:\n  e-spool:\n",
			[]string{"a-spool", "b-spool", "c-spool", "d-spool", "e-spool"}, nil},
		{"dbdiagram: /app/spool",
			"services:\n  api:\n    volumes: [\"dbdiagram-api-monitor-spool:/app/spool\"]\nvolumes:\n  dbdiagram-api-monitor-spool:\n",
			[]string{"dbdiagram-api-monitor-spool"}, nil},
		{"hillview web: .next cache",
			"services:\n  web:\n    volumes:\n      - hillview-tv-web-next-cache:/app/.next/cache\nvolumes:\n  hillview-tv-web-next-cache:\n",
			[]string{"hillview-tv-web-next-cache"}, nil},
		{"sites: a cache outside the rule needs the label",
			"services:\n  sites:\n    volumes:\n      - sites-cache:/var/cache/sites\n      - sites-monitor-spool:/var/lib/monitor-spool\nvolumes:\n  sites-cache:\n  sites-monitor-spool:\n",
			[]string{"sites-monitor-spool"}, []string{"named volumes: sites-cache"}},
		{"sites labelled (map form)",
			"services:\n  sites:\n    volumes:\n      - sites-cache:/var/cache/sites\n      - sites-monitor-spool:/var/lib/monitor-spool\nvolumes:\n  sites-cache:\n    labels:\n      lattice.ephemeral: \"true\"\n  sites-monitor-spool:\n",
			[]string{"sites-cache", "sites-monitor-spool"}, nil},
		{"label list form and an unquoted bool",
			"services:\n  r:\n    volumes: [cache:/var/lib/homeview-cache, other:/data]\nvolumes:\n  cache:\n    labels: [\"lattice.ephemeral=true\"]\n  other:\n    labels:\n      lattice.ephemeral: true\n",
			[]string{"cache", "other"}, nil},
		{"agents: nats data blocks, the spool doesn't",
			"services:\n  api:\n    volumes: [monitor-spool:/var/lib/monitor-spool]\n  nats:\n    volumes: [nats-data:/data]\nvolumes:\n  monitor-spool:\n  nats-data:\n",
			[]string{"monitor-spool"}, []string{"named volumes: nats-data"}},
		{"opt-out label",
			"services:\n  a:\n    volumes: [spool:/var/lib/monitor-spool]\nvolumes:\n  spool:\n    labels:\n      lattice.ephemeral: \"false\"\n",
			nil, []string{"named volumes: spool"}},
		{"invalid label value",
			"services:\n  a:\n    volumes: [spool:/var/lib/monitor-spool]\nvolumes:\n  spool:\n    labels:\n      lattice.ephemeral: \"yes\"\n",
			nil, []string{"volume spool: lattice.ephemeral must be", "named volumes: spool"}},
		{"one volume at a spool and a data path holds data",
			"services:\n  a:\n    volumes: [v:/var/lib/monitor-spool]\n  b:\n    volumes: [v:/var/lib/data]\nvolumes:\n  v:\n",
			nil, []string{"named volumes: v"}},
		{"external volumes never move, even labelled",
			"services:\n  a:\n    volumes: [ext:/var/lib/monitor-spool]\nvolumes:\n  ext:\n    external: true\n    labels:\n      lattice.ephemeral: \"true\"\n",
			nil, []string{"named volumes: ext"}},
		{"bind mounts block, even at a spool path",
			"services:\n  a:\n    volumes:\n      - ./spool:/var/lib/monitor-spool\n      - /opt/openbucket/buckets:/app/buckets\n",
			nil, []string{"service a bind-mounts ./spool", "service a bind-mounts /opt/openbucket/buckets"}},
		{"long syntax: volume at a spool, tmpfs, bind",
			"services:\n  a:\n    volumes:\n      - type: volume\n        source: spool\n        target: /app/spool\n      - type: tmpfs\n        target: /tmp/x\n      - type: bind\n        source: /etc/x\n        target: /etc/x\nvolumes:\n  spool:\n",
			[]string{"spool"}, []string{"service a bind-mounts /etc/x"}},
		{"anonymous volumes: at a spool path fine, elsewhere blocks",
			"services:\n  a:\n    volumes: [/var/lib/monitor-spool, /data]\n",
			nil, []string{"service a mounts an anonymous volume at /data"}},
		{"unused top-level volumes don't block", "services:\n  a:\n    image: x\nvolumes:\n  leftover:\n", nil, nil},
		{"undeclared volume falls under the rule", "services:\n  a:\n    volumes: [s:/app/spool]\n", []string{"s"}, nil},
		{"compose does not parse", "services: [", nil, []string{"compose does not parse"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := tc.compose
			sv := ClassifyStackVolumes(&c)
			if !slices.Equal(sv.Ephemeral, tc.ephemeral) {
				t.Errorf("ephemeral = %v, want %v", sv.Ephemeral, tc.ephemeral)
			}
			if len(sv.Blockers) != len(tc.blockers) {
				t.Fatalf("blockers = %q, want %d like %q", sv.Blockers, len(tc.blockers), tc.blockers)
			}
			for i, want := range tc.blockers {
				if !strings.Contains(sv.Blockers[i], want) {
					t.Errorf("blocker %d = %q, want it to contain %q", i, sv.Blockers[i], want)
				}
			}
		})
	}
	if sv := ClassifyStackVolumes(nil); len(sv.Blockers) != 0 || len(sv.Ephemeral) != 0 {
		t.Errorf("no compose: %+v", sv)
	}
}

func TestRecordVolumeClassification(t *testing.T) {
	compose := "services:\n  a:\n    volumes: [spool:/var/lib/monitor-spool, keep:/var/lib/monitor-spool]\nvolumes:\n  spool:\n  keep:\n    labels:\n      lattice.ephemeral: \"false\"\n"
	sv := ClassifyStackVolumes(&compose)
	for _, v := range []string{"", "{}", "[]", "null", `{"spool":"/var/lib/monitor-spool"}`, `{"spool":"/var/lib/monitor-spool:rw"}`, `{"cache":"/app/.next/cache"}`} {
		if b := sv.RecordMountBlockers("a", v); len(b) != 0 {
			t.Errorf("record %q blocks: %v", v, b)
		}
	}
	for _, v := range []string{`{"./data":"/data"}`, `{"keep":"/var/lib/monitor-spool"}`, `{"spool":"/var/lib/data"}`, `not json`} {
		if b := sv.RecordMountBlockers("legacy-app", v); len(b) != 1 || b[0] != "container legacy-app mounts volumes" {
			t.Errorf("record %q: %v", v, b)
		}
	}
	if !slices.Contains(sv.Ephemeral, "cache") {
		t.Errorf("a record's ephemeral mount is listed: %v", sv.Ephemeral)
	}
	spool, data := "/app/spool", "/data"
	if !sv.StackVolumeRowEphemeral("rowspool", &spool) || sv.StackVolumeRowEphemeral("rowdata", &data) || sv.StackVolumeRowEphemeral("nopath", nil) ||
		sv.StackVolumeRowEphemeral("keep", &spool) {
		t.Error("stack volume rows")
	}
}

func TestPlanMovesStacksWithEphemeralVolumes(t *testing.T) {
	in := moveFixture()
	in.MoveStateless = true
	in.Stacks[100] = append(in.Stacks[100],
		structs.Stack{ID: 5, Name: "Forta", ComposeYAML: sp("services:\n  forta:\n    image: x\n    volumes:\n      - forta-monitor-spool:/var/lib/monitor-spool\nvolumes:\n  forta-monitor-spool:\n")},
		structs.Stack{ID: 6, Name: "legacy-spool"})
	in.RecordEphemeral = map[int][]string{6: {"old-spool"}}
	p := BuildServerOpPlan(in)
	if !p.Ready {
		t.Fatalf("spool-only stacks don't block: %v", p.Blockers)
	}
	st := map[string]PlanStack{}
	for _, s := range p.Workers[0].Stacks {
		st[s.Name] = s
	}
	f := st["Forta"]
	if !f.Movable || !f.WillMove || f.MoveNote != EphemeralMoveNote || !slices.Equal(f.EphemeralVolumes, []string{"forta-monitor-spool"}) {
		t.Errorf("Forta: %+v", f)
	}
	if l := st["legacy-spool"]; !l.WillMove || l.MoveNote != EphemeralMoveNote || !slices.Equal(l.EphemeralVolumes, []string{"old-spool"}) {
		t.Errorf("record-only ephemeral: %+v", l)
	}
	if w := st["web"]; w.MoveNote != "" || w.EphemeralVolumes == nil || len(w.EphemeralVolumes) != 0 {
		t.Errorf("web has no volumes, no note, [] not null: %+v", w)
	}
	var moved []string
	for _, m := range PlannedMoves(p) {
		if m.Name == "Forta" {
			moved = m.EphemeralVolumes
		}
	}
	if !slices.Equal(moved, []string{"forta-monitor-spool"}) {
		t.Errorf("the run's move carries the ephemeral volumes: %v", moved)
	}

	// Without move_stateless it is movable (not a data blocker) but still
	// on the server, so it blocks like any stack; no note.
	in.MoveStateless = false
	p = BuildServerOpPlan(in)
	for _, s := range p.Workers[0].Stacks {
		if s.Name == "Forta" && (!s.Movable || s.WillMove || s.MoveNote != "" || len(s.EphemeralVolumes) != 1) {
			t.Errorf("Forta without the flag: %+v", s)
		}
	}
}
