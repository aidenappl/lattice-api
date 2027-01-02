package routers

import (
	"testing"

	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/structs"
)

// APL-1389: recent container memory is indexed per worker by container id
// and name; a key seen twice keeps the larger value, and a stack sums its
// containers (by id, else by name).
func TestContainerUsageByWorker(t *testing.T) {
	id := func(i int) *int { return &i }
	u := containerUsageByWorker([]query.ContainerMemory{
		{WorkerID: 1, ContainerID: id(11), ContainerName: "web", MaxMemUsageMB: 300},
		// A rolling deploy's copy reports under the same container id.
		{WorkerID: 1, ContainerID: id(11), ContainerName: "web-lattice-updating", MaxMemUsageMB: 450},
		// The container recreated under a new id keeps its name.
		{WorkerID: 1, ContainerID: id(19), ContainerName: "web", MaxMemUsageMB: 200},
		{WorkerID: 1, ContainerName: "sidecar", MaxMemUsageMB: 40},
		{WorkerID: 2, ContainerID: id(21), ContainerName: "web", MaxMemUsageMB: 999},
	})
	w1 := u[1]
	if w1.byID[11] != 450 || w1.byID[19] != 200 || w1.byName["web"] != 300 || w1.byName["sidecar"] != 40 {
		t.Errorf("worker 1: %+v", w1)
	}
	if u[2].byName["web"] != 999 || len(u[2].byID) != 1 {
		t.Errorf("worker 2 is separate: %+v", u[2])
	}
	mb, ok := stackMemoryUse([]structs.Container{{ID: 11, Name: "web"}, {ID: 77, Name: "sidecar"}, {ID: 78, Name: "none"}}, w1)
	if !ok || mb != 490 {
		t.Errorf("stack: %v %v, want 450 (by id) + 40 (by name)", mb, ok)
	}
	if _, ok := stackMemoryUse([]structs.Container{{ID: 5, Name: "x"}}, u[3]); ok {
		t.Error("a worker with no samples has no estimate")
	}
}
