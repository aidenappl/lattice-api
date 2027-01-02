package routers

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/aidenappl/lattice-api/socket"
	"github.com/aidenappl/lattice-api/structs"
)

func TestNormalizeMAC(t *testing.T) {
	for in, want := range map[string]string{
		"00155D0A0B0C":      "00:15:5d:0a:0b:0c",
		"00-15-5D-0A-0B-0C": "00:15:5d:0a:0b:0c",
		"00:15:5d:0a:0b:0c": "00:15:5d:0a:0b:0c",
		"0015.5d0a.0b0c":    "00:15:5d:0a:0b:0c",
	} {
		if got, ok := NormalizeMAC(in); !ok || got != want {
			t.Errorf("NormalizeMAC(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	for _, bad := range []string{"", "000000000000", "00155D0A0B", "zz155D0A0B0C", "00155D0A0B0C0D"} {
		if got, ok := NormalizeMAC(bad); ok {
			t.Errorf("NormalizeMAC(%q) = %q, want refused", bad, got)
		}
	}
}

func TestCleanObserved(t *testing.T) {
	if CleanObservedMACs(nil) != nil || CleanObservedIPs(nil) != nil {
		t.Error("nil (not reported) must stay nil")
	}
	macs := CleanObservedMACs([]string{"00155D0A0B0C", "00-15-5d-0a-0b-0c", "000000000000", "junk", "00155D0A0B0D"})
	if !slices.Equal(macs, []string{"00:15:5d:0a:0b:0c", "00:15:5d:0a:0b:0d"}) {
		t.Errorf("macs: %v", macs)
	}
	ips := CleanObservedIPs([]string{" 10.15.10.50 ", "0.0.0.0", "::", "fe80::1", "10.15.10.50", "nope"})
	if !slices.Equal(ips, []string{"10.15.10.50", "fe80::1"}) {
		t.Errorf("ips: %v", ips)
	}
	var many []string
	for i := 0; i < 40; i++ {
		many = append(many, "10.0.0."+string(rune('0'+i%10))+string(rune('0'+i/10)))
	}
	if got := CleanObservedIPs(many); len(got) != maxObservedIPs {
		t.Errorf("ips are capped at %d, got %d", maxObservedIPs, len(got))
	}
}

func TestNormalizeAdoptName(t *testing.T) {
	for in, want := range map[string]string{
		"APLB Worker 1":  "worker-1",
		"worker-1":       "worker-1",
		"Geo":            "geo",
		"geo-worker":     "geo",
		"Courier Worker": "courier",
		"courier_worker": "courier",
		"APLB  CDN":      "cdn",
		"worker":         "worker",
		"  ":             "",
	} {
		if got := NormalizeAdoptName(in); got != want {
			t.Errorf("NormalizeAdoptName(%q) = %q, want %q", in, got, want)
		}
	}
}

func adoptWorkers() []structs.Worker {
	return []structs.Worker{
		{ID: 1, Name: "worker-1", Hostname: "worker-1.aplb.local", IPAddress: sp("10.15.10.21"), Active: true},
		{ID: 2, Name: "geo-worker", Hostname: "geo", IPAddress: sp("10.15.10.22"), Active: true},
		{ID: 3, Name: "courier-worker", Hostname: "courier", IPAddress: sp("10.15.10.23"), Active: true},
		{ID: 4, Name: "old-geo", Hostname: "geo.old", Active: false},
		{ID: 5, Name: "small-db-worker", Hostname: "small-db", IPAddress: sp("10.15.10.50"), Active: true},
	}
}

func TestMatchAdoptWorker(t *testing.T) {
	ws := adoptWorkers()
	cases := []struct {
		name  string
		vm    structs.ServerVM
		taken map[int]bool
		by    string
		id    int
	}{
		{"ip wins over name", structs.ServerVM{Name: "Geo", IPs: []string{"10.15.10.23"}}, nil, "ip", 3},
		{"name when no ip matches", structs.ServerVM{Name: "APLB Worker 1", IPs: []string{"192.168.1.9"}}, nil, "name", 1},
		{"name without reported ips", structs.ServerVM{Name: "Courier"}, nil, "name", 3},
		{"hostname label", structs.ServerVM{Name: "small-db"}, nil, "name", 5},
		{"inactive workers don't count", structs.ServerVM{Name: "old-geo"}, nil, "none", 0},
		{"taken workers don't count", structs.ServerVM{Name: "Geo", IPs: []string{"10.15.10.22"}}, map[int]bool{2: true}, "none", 0},
		{"no match", structs.ServerVM{Name: "dc01"}, nil, "none", 0},
	}
	for _, c := range cases {
		m := MatchAdoptWorker(c.vm, ws, c.taken)
		if m.By != c.by {
			t.Errorf("%s: by %q, want %q", c.name, m.By, c.by)
			continue
		}
		if c.id == 0 && m.WorkerID != nil || c.id != 0 && (m.WorkerID == nil || *m.WorkerID != c.id) {
			t.Errorf("%s: worker %v, want %d", c.name, m.WorkerID, c.id)
		}
	}
	// Two workers share the name: ambiguous binds none.
	ws = append(ws, structs.Worker{ID: 6, Name: "geo", Hostname: "geo2", Active: true})
	m := MatchAdoptWorker(structs.ServerVM{Name: "Geo"}, ws, nil)
	if m.By != "ambiguous" || m.WorkerID != nil || !slices.Equal(m.Candidates, []int{2, 6}) {
		t.Errorf("ambiguous: %+v", m)
	}
	// Two workers claim the IP: ambiguous, and the name is not tried.
	ws[0].IPAddress = sp("10.15.10.22")
	m = MatchAdoptWorker(structs.ServerVM{Name: "APLB Worker 1", IPs: []string{"10.15.10.22"}}, ws, nil)
	if m.By != "ambiguous" || m.WorkerID != nil {
		t.Errorf("ambiguous ip: %+v", m)
	}
}

func TestAdoptHardware(t *testing.T) {
	m := &socket.HostMetricsVM{
		Disks: []socket.HostMetricsVMDisk{{MaxBytes: 64 << 30, SizeBytes: 10 << 30}, {SizeBytes: 1<<30 + 1}},
		NICs:  []socket.HostMetricsVMNIC{{MAC: "000000000000"}, {MAC: "00155D0A0B0C"}},
	}
	disk, mac, ok := AdoptHardware(structs.ServerVM{}, m)
	if !ok || mac != "00:15:5d:0a:0b:0c" || disk != 66 {
		t.Errorf("from metrics: disk %d mac %q ok %v", disk, mac, ok)
	}
	// The capacity's macs win over the metrics' NICs.
	_, mac, _ = AdoptHardware(structs.ServerVM{MACs: []string{"00:15:5d:00:00:01"}}, m)
	if mac != "00:15:5d:00:00:01" {
		t.Errorf("capacity mac: %q", mac)
	}
	if _, _, ok := AdoptHardware(structs.ServerVM{}, nil); ok {
		t.Error("no mac anywhere must refuse")
	}
	disk, _, ok = AdoptHardware(structs.ServerVM{MACs: []string{"00:15:5d:00:00:01"}}, nil)
	if !ok || disk != 0 {
		t.Errorf("without metrics: disk %d ok %v", disk, ok)
	}
}

func TestAdoptIPAndStatus(t *testing.T) {
	w := &structs.Worker{IPAddress: sp(" 10.15.10.50 ")}
	if got := adoptIP(structs.ServerVM{IPs: []string{"10.0.0.1"}}, w); got == nil || *got != "10.15.10.50" {
		t.Errorf("worker ip wins: %v", got)
	}
	if got := adoptIP(structs.ServerVM{IPs: []string{"fe80::1", "10.0.0.1"}}, nil); got == nil || *got != "10.0.0.1" {
		t.Errorf("first ipv4: %v", got)
	}
	if got := adoptIP(structs.ServerVM{IPs: []string{"fe80::1"}}, nil); got == nil || *got != "fe80::1" {
		t.Errorf("first ip: %v", got)
	}
	if adoptIP(structs.ServerVM{}, nil) != nil {
		t.Error("no ip: nil")
	}
	if adoptedStatus("Running") != structs.VM_ONLINE || adoptedStatus("Off") != structs.VM_STOPPED || adoptedStatus("") != structs.VM_STOPPED {
		t.Error("adoptedStatus")
	}
}

func TestAdoptedRefusal(t *testing.T) {
	if AdoptedRefusal(&structs.VM{ID: 1, Origin: structs.VM_ORIGIN_CREATED}, "destroy") != nil ||
		AdoptedRefusal(&structs.VM{ID: 1}, "destroy") != nil || AdoptedRefusal(nil, "destroy") != nil {
		t.Fatal("only adopted vms are refused")
	}
	for _, op := range []string{"destroy", "resize", "retry"} {
		e := AdoptedRefusal(&structs.VM{ID: 7, Origin: structs.VM_ORIGIN_ADOPTED}, op)
		if e == nil || e.Status != 409 || e.Code != ErrCodeVMAdopted {
			t.Fatalf("%s: %+v", op, e)
		}
		b, _ := json.Marshal(e.Data)
		if !json.Valid(b) || !strings.Contains(string(b), `"code":"vm_adopted"`) || !strings.Contains(string(b), `"op":"`+op+`"`) {
			t.Errorf("%s data: %s", op, b)
		}
	}
}

func TestHostRefusal(t *testing.T) {
	detail, _ := json.Marshal(map[string]any{"message": "marked for 12", "other_lattice_vm_id": 12})
	e := hostRefusal(vmOpAdopt, socket.HostJobStatus{Status: "failed", Error: socket.VMErrAlreadyAdopted, Detail: detail})
	if e.Status != 409 || e.Data.(map[string]any)["other_lattice_vm_id"] != 12 {
		t.Errorf("already adopted: %+v", e)
	}
	if e := hostRefusal(vmOpRelease, socket.HostJobStatus{Error: socket.VMErrNotFound}); e.Status != 404 {
		t.Errorf("not found: %+v", e)
	}
	if e := hostRefusal(vmOpAdopt, socket.HostJobStatus{Error: "internal"}); e.Status != 502 {
		t.Errorf("other: %+v", e)
	}
	var ve *VMError
	if !errors.As(error(hostRefusal(vmOpAdopt, socket.HostJobStatus{Error: "x"})), &ve) {
		t.Error("hostRefusal is a *VMError")
	}
}

func TestReleaseRefusesWhatItCantRelease(t *testing.T) {
	s := &VMService{}
	for name, vm := range map[string]*structs.VM{
		"created":   {ID: 1, Origin: structs.VM_ORIGIN_CREATED, Status: structs.VM_ONLINE},
		"destroyed": {ID: 2, Origin: structs.VM_ORIGIN_ADOPTED, Status: structs.VM_DESTROYED},
		"pending":   {ID: 3, Origin: structs.VM_ORIGIN_ADOPTED, Status: structs.VM_PENDING},
		"no hv id":  {ID: 4, Origin: structs.VM_ORIGIN_ADOPTED, Status: structs.VM_ONLINE},
	} {
		if _, err := s.Release(t.Context(), vm); err == nil {
			t.Errorf("%s: want a refusal", name)
		} else if ve, ok := err.(*VMError); !ok || ve.Status != 409 {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestJobWaiters(t *testing.T) {
	s := &VMService{}
	ch, done := s.watchJob("vm-1-adopt-aa")
	s.notifyJob(socket.HostJobStatus{JobID: "vm-1-adopt-aa", Status: "succeeded"})
	s.notifyJob(socket.HostJobStatus{JobID: "vm-1-adopt-aa", Status: "failed"}) // nobody waits any more: dropped
	if j := <-ch; j.Status != "succeeded" {
		t.Errorf("got %+v", j)
	}
	done()
	if len(s.waiters) != 0 {
		t.Errorf("waiters left: %v", s.waiters)
	}
}

func TestPlanAdoptedVMs(t *testing.T) {
	in := planFixture()
	in.Observed = append(in.Observed,
		structs.ServerVM{HVID: "d", Name: "APLB Worker 1", State: sp("Running"), LatticeVMID: ip(11), Managed: true},
		structs.ServerVM{HVID: "e", Name: "Geo", State: sp("Running"), LatticeVMID: ip(12), Managed: true})
	in.LatticeVMs = append(in.LatticeVMs,
		structs.VM{ID: 11, Name: "APLB Worker 1", Status: structs.VM_ONLINE, WorkerID: ip(102), Origin: structs.VM_ORIGIN_ADOPTED},
		structs.VM{ID: 12, Name: "Geo", Status: structs.VM_ONLINE, Origin: structs.VM_ORIGIN_ADOPTED})
	in.Workers = append(in.Workers, PlanInputWorker{ID: 102, Name: "worker-1", ServerID: ip(1), Active: true, Connected: true})
	in.BoundWorkers = append(in.BoundWorkers, 102)
	in.Stacks[102] = []structs.Stack{{ID: 9, Name: "api", ComposeYAML: sp("services:\n  api:\n    image: nginx\n")}}
	in.Workers[3].FreeMemoryMB = fp(4096) // w3: a move needs a target that reports room (APL-1389)
	in.MoveStateless = true
	p := BuildServerOpPlan(in)

	if !slices.Equal(p.GoingDownVMs, []string{"Geo"}) {
		t.Errorf("going_down_vms: %v", p.GoingDownVMs)
	}
	origins := map[int]string{}
	for _, v := range p.ManagedVMs {
		origins[v.VMID] = v.Origin
	}
	if origins[10] != structs.VM_ORIGIN_CREATED || origins[11] != structs.VM_ORIGIN_ADOPTED || origins[12] != structs.VM_ORIGIN_ADOPTED {
		t.Errorf("origins: %v", origins)
	}
	var w *PlanWorker
	for i := range p.Workers {
		if p.Workers[i].WorkerID == 102 {
			w = &p.Workers[i]
		}
	}
	if w == nil || w.VMID == nil || *w.VMID != 11 {
		t.Fatalf("the adopted vm's worker goes down with it: %+v", p.Workers)
	}
	if len(w.Stacks) != 1 || !w.Stacks[0].WillMove {
		t.Errorf("move_stateless drains it like a created vm's: %+v", w.Stacks)
	}
	if len(p.UnmanagedVMs) != 2 {
		t.Errorf("unmanaged vms unchanged: %+v", p.UnmanagedVMs)
	}
	if !p.Ready {
		t.Errorf("blockers: %v", p.Blockers)
	}
}
