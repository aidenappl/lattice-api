package main

import (
	"reflect"
	"testing"

	"github.com/aidenappl/lattice-api/structs"
)

func TestParseInventoryNames(t *testing.T) {
	tests := []struct {
		name    string
		payload map[string]any
		want    []string
		ok      bool
	}{
		{"names", map[string]any{"container_names": []any{"a", "", "b"}}, []string{"a", "b"}, true},
		{"empty list is a real answer", map[string]any{"container_names": []any{}}, []string{}, true},
		{"absent", map[string]any{}, nil, false},
		{"wrong type", map[string]any{"container_names": "a"}, nil, false},
		{"non-string item", map[string]any{"container_names": []any{"a", 1}}, nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parseInventoryNames(tt.payload)
			if ok != tt.ok || !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %v, %v; want %v, %v", got, ok, tt.want, tt.ok)
			}
		})
	}
}

// The APL-963 case: four running geo containers removed by the runner.
func TestContainersGoneFromInventory(t *testing.T) {
	inventoryMisses.Lock()
	inventoryMisses.n = map[int]int{}
	inventoryMisses.Unlock()

	containers := []structs.Container{
		{ID: 1, Name: "geo-api-1", Status: "running"},
		{ID: 2, Name: "photon-blue", Status: "running"},
		{ID: 3, Name: "geo-web", Status: "running"},
		{ID: 4, Name: "geo-new", Status: "pending"},
		{ID: 5, Name: "geo-old", Status: "stopped"},
		{ID: 6, Name: "legacy", Status: "paused"},
	}
	// legacy is listed under a legacy 6-char deploy suffix.
	inv := []string{"geo-web", "legacy-x7k2m9"}

	if gone := containersGoneFromInventory(containers, inv, inventoryBusy{}, nil); len(gone) != 0 {
		t.Fatalf("first miss marked %v; want none (swap tolerance)", gone)
	}
	gone := containersGoneFromInventory(containers, inv, inventoryBusy{}, nil)
	var names []string
	for _, c := range gone {
		names = append(names, c.Name)
	}
	if want := []string{"geo-api-1", "photon-blue"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("second miss marked %v; want %v", names, want)
	}

	// Back in one inventory resets the count.
	containersGoneFromInventory(containers, []string{"geo-api-1", "photon-blue", "geo-web", "legacy"}, inventoryBusy{}, nil)
	if gone := containersGoneFromInventory(containers, []string{"photon-blue", "geo-web", "legacy"}, inventoryBusy{}, nil); len(gone) != 0 {
		t.Fatalf("one miss after reappearing marked %v; want none", gone)
	}
}

// Deploys and recreates must never read as missing: a container absent
// while busy, or while its stack deploys, resets its count; the next
// non-busy miss is only the first.
func TestContainersGoneFromInventorySkipsBusy(t *testing.T) {
	inventoryMisses.Lock()
	inventoryMisses.n = map[int]int{}
	inventoryMisses.Unlock()
	containers := []structs.Container{
		{ID: 11, StackID: 48, Name: "geo-api-1", Status: "running"},
		{ID: 12, StackID: 48, Name: "photon-blue", Status: "running"},
		{ID: 13, StackID: 7, Name: "web", Status: "running"},
	}
	stacks := map[int]string{48: "geo", 7: "site"}
	names := func(cs []structs.Container) []string {
		out := []string{}
		for _, c := range cs {
			out = append(out, c.Name)
		}
		return out
	}
	cases := []struct {
		name string
		busy inventoryBusy
		want []string
	}{
		{"first miss", inventoryBusy{}, []string{}},
		// The runner deploys geo: its containers are skipped (count reset),
		// web keeps counting.
		{"runner deploying geo", inventoryBusy{stackNames: map[string]bool{"geo": true}}, []string{"web"}},
		{"geo misses once after the deploy (web marked before; back now)", inventoryBusy{}, []string{}},
		// lattice-api has geo in status deploying; a recreate swaps
		// photon-blue under its temp name.
		{"api deploying geo", inventoryBusy{stackIDs: map[int]bool{48: true}}, []string{}},
		{"photon-blue mid-recreate", inventoryBusy{containers: map[string]bool{"photon-blue": true}}, []string{}},
		{"two clean misses in a row", inventoryBusy{}, []string{"geo-api-1"}},
	}
	for i, c := range cases {
		inv := []string{}
		if i >= 2 {
			inv = []string{"web"} // web came back after it was marked
		}
		got := names(containersGoneFromInventory(containers, inv, c.busy, stacks))
		if !reflect.DeepEqual(got, c.want) {
			t.Fatalf("%s: marked %v, want %v", c.name, got, c.want)
		}
	}
}

func TestParseInventoryBusy(t *testing.T) {
	b := parseInventoryBusy(map[string]any{"busy_containers": []any{"geo-api-1", ""}, "busy_stacks": []any{"geo", 3}})
	if !b.containers["geo-api-1"] || len(b.containers) != 1 || !b.stackNames["geo"] || len(b.stackNames) != 1 {
		t.Fatalf("%+v", b)
	}
	if b := parseInventoryBusy(map[string]any{}); len(b.containers)+len(b.stackNames) != 0 {
		t.Fatalf("older runner: %+v", b)
	}
}
