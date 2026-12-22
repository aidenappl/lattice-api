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

	if gone := containersGoneFromInventory(containers, inv); len(gone) != 0 {
		t.Fatalf("first miss marked %v; want none (swap tolerance)", gone)
	}
	gone := containersGoneFromInventory(containers, inv)
	var names []string
	for _, c := range gone {
		names = append(names, c.Name)
	}
	if want := []string{"geo-api-1", "photon-blue"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("second miss marked %v; want %v", names, want)
	}

	// Back in one inventory resets the count.
	containersGoneFromInventory(containers, []string{"geo-api-1", "photon-blue", "geo-web", "legacy"})
	if gone := containersGoneFromInventory(containers, []string{"photon-blue", "geo-web", "legacy"}); len(gone) != 0 {
		t.Fatalf("one miss after reappearing marked %v; want none", gone)
	}
}
