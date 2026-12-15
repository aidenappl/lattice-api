package query

import (
	"database/sql"
	"database/sql/driver"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// A one-table, one-row stand-in for MariaDB that understands exactly the SQL
// the containers queries emit: UPDATE containers SET a = ?, ... WHERE id = ?,
// and SELECT <containerColumns> FROM containers .... Every SELECT returns the
// row's current values in the order of the column list it was asked for, so a
// query that projected a different column set, or read a different column for
// started_at, would scan a different value.
type fakeContainerRow struct {
	mu   sync.Mutex
	cols map[string]driver.Value
}

var (
	fakeRow     = &fakeContainerRow{}
	setClauseRe = regexp.MustCompile(`(\w+) = \?`)
)

func init() { sql.Register("fakecontainers", fakeDriver{}) }

type fakeDriver struct{}

func (fakeDriver) Open(string) (driver.Conn, error) { return fakeConn{}, nil }

type fakeConn struct{}

func (fakeConn) Prepare(q string) (driver.Stmt, error) { return fakeStmt{q: q}, nil }
func (fakeConn) Close() error                          { return nil }
func (fakeConn) Begin() (driver.Tx, error)             { return nil, fmt.Errorf("no transactions") }

type fakeStmt struct{ q string }

func (fakeStmt) Close() error  { return nil }
func (fakeStmt) NumInput() int { return -1 }

func (s fakeStmt) Exec(args []driver.Value) (driver.Result, error) {
	if !strings.HasPrefix(s.q, "UPDATE containers SET ") {
		return nil, fmt.Errorf("unexpected exec: %s", s.q)
	}
	set := strings.SplitN(strings.TrimPrefix(s.q, "UPDATE containers SET "), " WHERE ", 2)[0]
	fakeRow.mu.Lock()
	defer fakeRow.mu.Unlock()
	for i, m := range setClauseRe.FindAllStringSubmatch(set, -1) {
		fakeRow.cols["containers."+m[1]] = args[i]
	}
	return driver.RowsAffected(1), nil
}

func (s fakeStmt) Query(args []driver.Value) (driver.Rows, error) {
	if !strings.HasPrefix(s.q, "SELECT ") || !strings.Contains(s.q, " FROM containers") {
		return nil, fmt.Errorf("unexpected query: %s", s.q)
	}
	cols := strings.Split(strings.SplitN(strings.TrimPrefix(s.q, "SELECT "), " FROM ", 2)[0], ", ")
	fakeRow.mu.Lock()
	defer fakeRow.mu.Unlock()
	row := make([]driver.Value, len(cols))
	for i, c := range cols {
		v, ok := fakeRow.cols[c]
		if !ok {
			return nil, fmt.Errorf("query selects unknown column %q", c)
		}
		row[i] = v
	}
	return &fakeRows{cols: cols, row: row}, nil
}

type fakeRows struct {
	cols []string
	row  []driver.Value
	done bool
}

func (r *fakeRows) Columns() []string { return r.cols }
func (r *fakeRows) Close() error      { return nil }
func (r *fakeRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	copy(dest, r.row)
	return nil
}

// APL-672: a container's started_at must be the same from every endpoint —
// GET /containers/{id} (GetContainerByID), GET /stacks/{id}/containers
// (ListContainersByStack), GET /containers (ListAllContainers) and the name
// lookup the runner message handlers use (GetContainerByName) — and must move
// when a recreate or redeploy writes it.
func TestContainerStartedAtAgreesAcrossEndpointsAfterUpdate(t *testing.T) {
	inserted := time.Date(2026, 12, 15, 1, 43, 38, 0, time.UTC)
	fakeRow.mu.Lock()
	fakeRow.cols = map[string]driver.Value{}
	for _, c := range containerColumns {
		fakeRow.cols[c] = nil
	}
	for k, v := range map[string]driver.Value{
		"containers.id": int64(907), "containers.stack_id": int64(31), "containers.name": "ledger-api",
		"containers.image": "registry.appleby.cloud/ledger-api", "containers.tag": "latest",
		"containers.status": "running", "containers.replicas": int64(1), "containers.restart_policy": "unless-stopped",
		"containers.health_status": "healthy", "containers.active": true,
		"containers.started_at": inserted.Add(45 * time.Second), "containers.updated_at": inserted, "containers.inserted_at": inserted,
	} {
		fakeRow.cols[k] = v
	}
	fakeRow.mu.Unlock()

	conn, err := sql.Open("fakecontainers", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	// Deployment 379 recreated ledger-api at 02:21; completion stamps it.
	redeployed := time.Date(2026, 12, 15, 2, 21, 40, 0, time.UTC)
	running := "running"
	updated, err := UpdateContainer(conn, 907, UpdateContainerRequest{Status: &running, StartedAt: &redeployed})
	if err != nil {
		t.Fatal(err)
	}

	reads := map[string]func() (*time.Time, error){
		"UpdateContainer result": func() (*time.Time, error) { return updated.StartedAt, nil },
		"GetContainerByID": func() (*time.Time, error) {
			c, err := GetContainerByID(conn, 907)
			if err != nil {
				return nil, err
			}
			return c.StartedAt, nil
		},
		"GetContainerByName": func() (*time.Time, error) {
			c, err := GetContainerByName(conn, "ledger-api")
			if err != nil {
				return nil, err
			}
			return c.StartedAt, nil
		},
		"ListContainersByStack": func() (*time.Time, error) {
			cs, err := ListContainersByStack(conn, 31)
			if err != nil || len(*cs) != 1 {
				return nil, fmt.Errorf("got %v, %v", cs, err)
			}
			return (*cs)[0].StartedAt, nil
		},
		"ListAllContainers": func() (*time.Time, error) {
			cs, err := ListAllContainers(conn, ListAllContainersRequest{})
			if err != nil || len(*cs) != 1 {
				return nil, fmt.Errorf("got %v, %v", cs, err)
			}
			return (*cs)[0].StartedAt, nil
		},
	}
	for name, read := range reads {
		got, err := read()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got == nil || !got.Equal(redeployed) {
			t.Errorf("%s: started_at = %v, want %v", name, got, redeployed)
		}
	}
}
