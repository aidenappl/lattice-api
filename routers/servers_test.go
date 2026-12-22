package routers

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/aidenappl/lattice-api/socket"
	"github.com/aidenappl/lattice-api/structs"
)

func TestComputeServerCapacity(t *testing.T) {
	id := 7
	vms := []structs.ServerVM{
		{HVID: "a", VCPUs: 4, StartupMB: 4096, AssignedMB: 8192, Managed: true, LatticeVMID: &id}, // dynamic, grew
		{HVID: "b", VCPUs: 2, StartupMB: 2048, AssignedMB: 0},                                     // stopped
	}
	tests := []struct {
		name                     string
		lps                      int
		ratio                    float64
		total, reserve           int64
		vms                      []structs.ServerVM
		budget, vfree            int
		allocMB, allocatableMB   int64
		managedVCPU, unmanagedMB int64
	}{
		{"empty host", 16, 4, 65536, 6144, nil, 64, 64, 0, 59392, 0, 0},
		{"two vms", 16, 4, 65536, 6144, vms, 64, 58, 10240, 49152, 4, 2048},
		{"fractional ratio floors", 6, 1.5, 32768, 0, nil, 9, 9, 0, 32768, 0, 0},
		{"ratio 0 means 1", 8, 0, 16384, 0, nil, 8, 8, 0, 16384, 0, 0},
		{"over budget goes negative", 1, 1, 8192, 6144, vms, 1, -5, 10240, -8192, 4, 2048},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := ComputeServerCapacity(tt.lps, tt.ratio, tt.total, tt.reserve, tt.vms)
			if s.VCPUBudget != tt.budget || s.VCPUFree != tt.vfree {
				t.Errorf("vcpu budget/free = %d/%d, want %d/%d", s.VCPUBudget, s.VCPUFree, tt.budget, tt.vfree)
			}
			if s.MemoryAllocatedMB != tt.allocMB || s.MemoryAllocatableMB != tt.allocatableMB {
				t.Errorf("mem allocated/allocatable = %d/%d, want %d/%d", s.MemoryAllocatedMB, s.MemoryAllocatableMB, tt.allocMB, tt.allocatableMB)
			}
			if int64(s.VCPUAllocatedManaged) != tt.managedVCPU || s.MemoryAllocatedUnmanagedMB != tt.unmanagedMB {
				t.Errorf("managed vcpu/unmanaged mb = %d/%d, want %d/%d", s.VCPUAllocatedManaged, s.MemoryAllocatedUnmanagedMB, tt.managedVCPU, tt.unmanagedMB)
			}
		})
	}
}

func TestParseLatticeVMID(t *testing.T) {
	tests := []struct {
		notes string
		want  int // 0 = nil
	}{
		{"lattice-vm:42", 42},
		{"managed by Lattice\nlattice-vm:7 do not edit", 7},
		{"lattice-vm:", 0},
		{"lattice-vm:abc", 0},
		{"lattice-vm:0", 0},
		{"", 0},
		{"some other vm", 0},
	}
	for _, tt := range tests {
		got := ParseLatticeVMID(tt.notes)
		if (got == nil) != (tt.want == 0) || (got != nil && *got != tt.want) {
			t.Errorf("ParseLatticeVMID(%q) = %v, want %d", tt.notes, got, tt.want)
		}
	}
}

func TestValidateHostJoin(t *testing.T) {
	tests := []struct {
		name string
		req  socket.HostJoinRequest
		want string
	}{
		{"ok", socket.HostJoinRequest{JoinToken: "t", Hostname: "hv01"}, ""},
		{"no token", socket.HostJoinRequest{Hostname: "hv01"}, "join_token is required"},
		{"no hostname", socket.HostJoinRequest{JoinToken: "t", Hostname: "  "}, "hostname is required"},
		{"long hostname", socket.HostJoinRequest{JoinToken: "t", Hostname: strings.Repeat("h", 256)}, "a field is too long"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := validateHostJoin(tt.req); got != tt.want {
				t.Errorf("validateHostJoin = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestUpdateServerBodyValidate(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	i := func(v int) *int { return &v }
	s := func(v string) *string { return &v }
	tests := []struct {
		name    string
		body    updateServerBody
		wantErr bool
	}{
		{"empty", updateServerBody{}, false},
		{"ratio ok", updateServerBody{CPUOvercommitRatio: f(4)}, false},
		{"ratio too low", updateServerBody{CPUOvercommitRatio: f(0.5)}, true},
		{"ratio too high", updateServerBody{CPUOvercommitRatio: f(17)}, true},
		{"reserve negative", updateServerBody{RAMReserveMB: i(-1)}, true},
		{"blank name", updateServerBody{Name: s(" ")}, true},
		{"clear vswitch", updateServerBody{VMVSwitch: s("")}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.body.validate(); (err != nil) != tt.wantErr {
				t.Errorf("validate() err = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

// decode runs a raw host frame through the same decoder the socket uses.
func decode(t *testing.T, frame string, v any) {
	t.Helper()
	var msg socket.IncomingMessage
	if err := json.Unmarshal([]byte(frame), &msg); err != nil {
		t.Fatal(err)
	}
	msg.Raw = json.RawMessage(frame)
	if err := socket.DecodeHostPayload(msg, v); err != nil {
		t.Fatal(err)
	}
}

func TestHealthChecksFromHost(t *testing.T) {
	var h socket.HostHealth
	decode(t, `{"type":"host_health","payload":{"checks":[
		{"key":"disk_c","status":"warn","summary":"12% free","evidence":{"free_pct":12},"observed_at":"2026-12-20T10:00:00Z"},
		{"key":"","status":"ok"},
		{"key":"wsus","status":"bogus"}]}}`, &h)
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	got := HealthChecksFromHost(h, now)
	if len(got) != 2 {
		t.Fatalf("got %d checks, want 2 (keyless dropped)", len(got))
	}
	if got[0].Status != "warn" || got[0].Summary == nil || string(got[0].Evidence) != `{"free_pct":12}` {
		t.Errorf("first check = %+v", got[0])
	}
	if got[1].Status != socket.HostHealthUnknown || !got[1].ObservedAt.Equal(now) || got[1].Summary != nil {
		t.Errorf("second check = %+v, want unknown status, now, nil summary", got[1])
	}
}

func TestUpdatesFromHost(t *testing.T) {
	var u socket.HostUpdates
	decode(t, `{"type":"host_updates","payload":{"checked_at":"2026-12-20T10:00:00Z","check_ok":true,"source":"",
		"pending":[{"id":"KB5040000","title":"Cumulative","classification":"security","size_bytes":1000,"reboot_required":true},{"id":""}],
		"history":[{"id":"KB1","result":"succeeded","installed_at":"2026-12-01T00:00:00Z"},
		           {"id":"KB2","result":"failed","hresult":"0x80240022","installed_at":"2026-12-02T00:00:00Z"},
		           {"id":"KB3","result":"succeeded"}],
		"reboot_pending":true,"reboot_reasons":["cbs"],"licence":{"status":"licensed"}}}`, &u)
	source, pending, history, st := UpdatesFromHost(u)
	if source != "windows_update" {
		t.Errorf("source = %q, want default windows_update", source)
	}
	if len(pending) != 1 || pending[0].UpdateID != "KB5040000" || !pending[0].RebootRequired || pending[0].SizeBytes == nil {
		t.Errorf("pending = %+v", pending)
	}
	if len(history) != 2 || history[0].State != structs.UPDATE_STATE_INSTALLED || history[1].State != structs.UPDATE_STATE_FAILED ||
		history[1].HResult == nil || *history[1].HResult != "0x80240022" {
		t.Errorf("history = %+v (entries without installed_at dropped)", history)
	}
	if !st.CheckOK || st.CheckedAt == nil || !st.RebootPending || string(st.RebootReasons) != `["cbs"]` ||
		string(st.Licence) != `{"status":"licensed"}` || st.CheckError != nil {
		t.Errorf("status = %+v", st)
	}
}

func TestVMsFromCapacity(t *testing.T) {
	var c socket.HostCapacity
	decode(t, `{"type":"host_capacity","payload":{"logical_processors":16,"memory_total_mb":65536,"vms":[
		{"hv_id":"g1","name":"lattice-w1","notes":"lattice-vm:3","state":"Running","vcpus":4,"startup_mb":4096,"assigned_mb":4096},
		{"hv_id":"g2","name":"legacy","vcpus":2,"startup_mb":2048,"lattice_vm_id":null},
		{"hv_id":"g3","name":"explicit","lattice_vm_id":9},
		{"hv_id":"g1","name":"dup"},
		{"hv_id":"","name":"noid"}]}}`, &c)
	got := VMsFromCapacity(c)
	if len(got) != 3 {
		t.Fatalf("got %d vms, want 3 (dup and id-less dropped)", len(got))
	}
	if !got[0].Managed || *got[0].LatticeVMID != 3 {
		t.Errorf("g1 should be managed via notes: %+v", got[0])
	}
	if got[1].Managed || got[1].LatticeVMID != nil {
		t.Errorf("g2 should be unmanaged: %+v", got[1])
	}
	if !got[2].Managed || *got[2].LatticeVMID != 9 {
		t.Errorf("g3 should be managed via lattice_vm_id: %+v", got[2])
	}
}
