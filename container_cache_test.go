package main

import (
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/aidenappl/lattice-api/structs"
)

// fakeContainers answers lookups from a map and counts how often it is asked,
// standing in for query.GetContainerByName. Misses are wrapped the way the
// real query wraps them, so errors.Is(err, sql.ErrNoRows) is what is tested.
type fakeContainers struct {
	byName map[string]*structs.Container
	calls  map[string]int
}

func (f *fakeContainers) fetch(name string) (*structs.Container, error) {
	f.calls[name]++
	if c, ok := f.byName[name]; ok {
		return c, nil
	}
	return nil, fmt.Errorf("failed to scan container: %w", sql.ErrNoRows)
}

func newFakeCache(managed ...string) (*containerCache, *fakeContainers) {
	f := &fakeContainers{byName: map[string]*structs.Container{}, calls: map[string]int{}}
	for i, name := range managed {
		f.byName[name] = &structs.Container{ID: i + 1, Name: name}
	}
	return newContainerCache(f.fetch), f
}

// Runners stream logs for every container on the host. An unmanaged one used
// to cost a DB query and a warning per log line — 8k+ warnings a day.
func TestLookupForLogRemembersUnmanagedNames(t *testing.T) {
	c, f := newFakeCache("managed")

	_, err := c.LookupForLog("openbucket")
	if err == nil || errors.Is(err, errUnmanagedContainer) || !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("first miss: got %v, want the fresh sql.ErrNoRows so the caller warns once", err)
	}
	for i := range 50 {
		if _, err := c.LookupForLog("openbucket"); !errors.Is(err, errUnmanagedContainer) {
			t.Fatalf("repeat miss %d: got %v, want errUnmanagedContainer", i, err)
		}
	}
	if got := f.calls["openbucket"]; got != 1 {
		t.Errorf("DB queried %d times for an unmanaged name, want 1", got)
	}
}

func TestLookupForLog(t *testing.T) {
	tests := []struct {
		name    string
		prepare func(c *containerCache)
		lookup  string
		wantID  int
		wantErr error
	}{
		{
			name:   "managed container resolves",
			lookup: "managed",
			wantID: 1,
		},
		{
			name:    "fresh miss is the DB error",
			lookup:  "ghost",
			wantErr: sql.ErrNoRows,
		},
		{
			name: "remembered miss expires after unmanagedTTL",
			prepare: func(c *containerCache) {
				c.unmanaged["ghost"] = time.Now().Add(-unmanagedTTL - time.Second)
			},
			lookup:  "ghost",
			wantErr: sql.ErrNoRows,
		},
		{
			name: "Invalidate forgets a remembered miss",
			prepare: func(c *containerCache) {
				c.unmanaged["ghost"] = time.Now()
				c.Invalidate("ghost")
			},
			lookup:  "ghost",
			wantErr: sql.ErrNoRows,
		},
		{
			name: "InvalidateAll forgets remembered misses",
			prepare: func(c *containerCache) {
				c.unmanaged["ghost"] = time.Now()
				c.InvalidateAll()
			},
			lookup:  "ghost",
			wantErr: sql.ErrNoRows,
		},
		{
			// A name remembered as unmanaged that later resolves (created by a
			// deploy) must not stay shadowed once the DB answers for it.
			name: "a hit clears the remembered miss",
			prepare: func(c *containerCache) {
				c.unmanaged["managed"] = time.Now().Add(-unmanagedTTL - time.Second)
			},
			lookup: "managed",
			wantID: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := newFakeCache("managed")
			if tt.prepare != nil {
				tt.prepare(c)
			}
			got, err := c.LookupForLog(tt.lookup)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if got.ID != tt.wantID {
				t.Errorf("ID = %d, want %d", got.ID, tt.wantID)
			}
			if _, stillRemembered := c.unmanaged[tt.lookup]; stillRemembered {
				t.Errorf("%q still remembered as unmanaged after resolving", tt.lookup)
			}
		})
	}
}

// The status and heartbeat paths use GetContainerByName, which must keep
// falling through on a miss: a container deployed inside the window would
// otherwise have its state sync skipped.
func TestGetContainerByNameDoesNotRememberMisses(t *testing.T) {
	c, f := newFakeCache()
	for i := range 3 {
		if _, err := c.GetContainerByName("new-deploy"); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("lookup %d: got %v, want sql.ErrNoRows", i, err)
		}
	}
	if got := f.calls["new-deploy"]; got != 3 {
		t.Errorf("DB queried %d times, want 3 — misses must not be cached on this path", got)
	}
	if _, remembered := c.unmanaged["new-deploy"]; remembered {
		t.Error("GetContainerByName recorded a miss in unmanaged")
	}
}

func TestEvictExpiredPrunesUnmanaged(t *testing.T) {
	c, _ := newFakeCache()
	c.unmanaged["old"] = time.Now().Add(-unmanagedTTL - time.Second)
	c.unmanaged["recent"] = time.Now()
	c.evictExpired()
	if _, ok := c.unmanaged["old"]; ok {
		t.Error("expired unmanaged entry was not pruned")
	}
	if _, ok := c.unmanaged["recent"]; !ok {
		t.Error("live unmanaged entry was pruned")
	}
}

// APL-671: a compose update soft-deletes a stack's container records and
// inserts new ones under the same names. Until the cache is invalidated it
// keeps resolving the name to the retired record, so log lines, lifecycle
// events and status writes for the new container land on the dead row.
func TestInvalidateAllServesReplacedRecord(t *testing.T) {
	c, f := newFakeCache()
	f.byName["ledger-api"] = &structs.Container{ID: 905, Name: "ledger-api"}

	if got, err := c.LookupForLog("ledger-api"); err != nil || got.ID != 905 {
		t.Fatalf("before the update: got %v, %v; want 905", got, err)
	}

	// PUT /stacks/{id}/compose: 905 retired, 907 created.
	f.byName["ledger-api"] = &structs.Container{ID: 907, Name: "ledger-api"}
	if got, _ := c.LookupForLog("ledger-api"); got.ID != 905 {
		t.Fatalf("precondition: without invalidation the cache should still serve 905, got %d", got.ID)
	}

	c.InvalidateAll() // routers.ContainerRecordsChanged
	for _, lookup := range []func(string) (*structs.Container, error){c.LookupForLog, c.GetContainerByName} {
		if got, err := lookup("ledger-api"); err != nil || got.ID != 907 {
			t.Fatalf("after invalidation: got %v, %v; want the new record 907", got, err)
		}
	}
}

// A name that was unmanaged until a compose import created it must resolve as
// soon as the import commits, not after unmanagedTTL.
func TestInvalidateAllForgetsUnmanagedNames(t *testing.T) {
	c, f := newFakeCache()
	_, _ = c.LookupForLog("new-svc")
	if _, err := c.LookupForLog("new-svc"); !errors.Is(err, errUnmanagedContainer) {
		t.Fatalf("precondition: got %v, want errUnmanagedContainer", err)
	}
	f.byName["new-svc"] = &structs.Container{ID: 42, Name: "new-svc"}
	c.InvalidateAll()
	if got, err := c.LookupForLog("new-svc"); err != nil || got.ID != 42 {
		t.Fatalf("after invalidation: got %v, %v; want 42", got, err)
	}
}

// A lookup whose DB read raced an invalidation must not cache what it read:
// that row may be the very record the invalidation retired.
func TestFetchRacingInvalidationIsNotCached(t *testing.T) {
	var c *containerCache
	record := &structs.Container{ID: 905, Name: "ledger-api"}
	calls := 0
	c = newContainerCache(func(name string) (*structs.Container, error) {
		calls++
		read := record
		if calls == 1 {
			// The compose update commits and invalidates while this read is
			// in flight; the read already returned the retired row.
			record = &structs.Container{ID: 907, Name: "ledger-api"}
			c.InvalidateAll()
		}
		return read, nil
	})

	if got, _ := c.GetContainerByName("ledger-api"); got.ID != 905 {
		t.Fatalf("first read returns what the DB said at the time, got %d", got.ID)
	}
	if got, _ := c.GetContainerByName("ledger-api"); got.ID != 907 {
		t.Fatalf("second read: got %d, want 907 (the racing 905 must not have been cached)", got.ID)
	}
	if calls != 2 {
		t.Fatalf("fetch called %d times, want 2", calls)
	}
}
