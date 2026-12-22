package routers

import (
	"strings"
	"testing"

	"github.com/aidenappl/lattice-api/structs"
)

// A ?containers= subset must reach the worker as targeted, or the worker
// removes the rest of the stack as stale (APL-961, 2026-12-22 outage).
func TestTargetedDeploy(t *testing.T) {
	for param, want := range map[string]bool{
		"":                    false,
		"  ":                  false,
		"geo-updater":         true,
		"geo-api-1,geo-api-2": true,
	} {
		if got := targetedDeploy(param); got != want {
			t.Errorf("targetedDeploy(%q) = %v, want %v", param, got, want)
		}
	}
}

func TestSelectContainers(t *testing.T) {
	all := []structs.Container{{ID: 1, Name: "geo-api-1"}, {ID: 2, Name: "geo-api-2"}, {ID: 3, Name: "geo-updater"}}
	names := func(cs []structs.Container) string {
		var n []string
		for _, c := range cs {
			n = append(n, c.Name)
		}
		return strings.Join(n, ",")
	}
	for _, tc := range []struct {
		name, param, want, err string
	}{
		{"empty keeps all", "", "geo-api-1,geo-api-2,geo-updater", ""},
		{"subset", "geo-api-1,geo-api-2", "geo-api-1,geo-api-2", ""},
		{"order is the caller's", "geo-api-2, geo-api-1", "geo-api-2,geo-api-1", ""},
		{"one", "geo-updater", "geo-updater", ""},
		{"unknown", "geo-api-1,geo-api-3", "", `"geo-api-3" is not in this stack`},
		{"twice", "geo-api-1,geo-api-1", "", "named twice"},
		{"only commas", ",,", "", "names no container"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := selectContainers(all, tc.param)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("err = %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil || names(got) != tc.want {
				t.Fatalf("got %q, %v; want %q", names(got), err, tc.want)
			}
		})
	}
}
