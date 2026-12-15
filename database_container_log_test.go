package main

import "testing"

// Managed database containers live in database_instances, not containers, so
// their log lines never resolve to a container_id. They are stored by name and
// served by GET /database-instances/{id}/logs; they must not warn.
func TestIsDatabaseContainerName(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		{"lattice-db-NexusDB2", true},
		{"lattice-db-SNSDB", true},
		{"lattice-db-", false},
		{"lattice-dbdata-SNSDB", false},
		{"my-lattice-db-thing", false},
		{"forta-api", false},
		{"", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isDatabaseContainerName(tt.name); got != tt.want {
				t.Fatalf("isDatabaseContainerName(%q) = %v, want %v", tt.name, got, tt.want)
			}
		})
	}
}
