package routers

import (
	"strings"
	"testing"

	"github.com/aidenappl/lattice-api/structs"
)

func sp(s string) *string { return &s }
func ip(i int) *int       { return &i }

func TestFitVM(t *testing.T) {
	running := func(vcpu int, mb int64, lid *int) structs.ServerVM {
		return structs.ServerVM{HVID: "x", Name: "v", State: sp("Running"), VCPUs: vcpu, StartupMB: mb, AssignedMB: mb, LatticeVMID: lid}
	}
	cases := []struct {
		name     string
		in       FitInput
		spec     VMSpec
		fit      string
		shrink   *VMSpec
		reasons  string
		stoppedN int
	}{
		{
			// The user's example: 2 vCPU / 24 GB asked, 1 vCPU / 18 GB free.
			name: "user example no_fit with shrink_to",
			in:   FitInput{LogicalProcessors: 4, Ratio: 1, MemoryTotalMB: 32768, Observed: []structs.ServerVM{running(3, 14336, nil)}, StorageFreeBytes: -1},
			spec: VMSpec{VCPU: 2, RAMMB: 24576, DiskGB: 40}, fit: FIT_NO_FIT,
			shrink: &VMSpec{VCPU: 1, RAMMB: 18432, DiskGB: 40}, reasons: "cpu,memory",
		},
		{
			name: "fits",
			in:   FitInput{LogicalProcessors: 8, Ratio: 4, MemoryTotalMB: 65536, ReserveMB: 4096, StorageFreeBytes: 500 << 30},
			spec: VMSpec{VCPU: 4, RAMMB: 8192, DiskGB: 80}, fit: FIT_FITS,
		},
		{
			name: "overcommit within ratio",
			in:   FitInput{LogicalProcessors: 8, Ratio: 4, MemoryTotalMB: 65536, Observed: []structs.ServerVM{running(6, 8192, nil)}, StorageFreeBytes: -1},
			spec: VMSpec{VCPU: 4, RAMMB: 8192, DiskGB: 80}, fit: FIT_FITS_OVERCOMMIT,
		},
		{
			name: "ram strict: reserve counts",
			in:   FitInput{LogicalProcessors: 8, Ratio: 4, MemoryTotalMB: 16384, ReserveMB: 8192, StorageFreeBytes: -1},
			spec: VMSpec{VCPU: 2, RAMMB: 12288, DiskGB: 40}, fit: FIT_NO_FIT, shrink: &VMSpec{VCPU: 2, RAMMB: 8192, DiskGB: 40}, reasons: "memory",
		},
		{
			name: "pending vms hold capacity and disk",
			in: FitInput{LogicalProcessors: 4, Ratio: 1, MemoryTotalMB: 16384, StorageFreeBytes: 100 << 30,
				Pending: []PendingVM{{LatticeVMID: 7, VMSpec: VMSpec{VCPU: 2, RAMMB: 8192, DiskGB: 80}}}},
			spec: VMSpec{VCPU: 2, RAMMB: 8192, DiskGB: 40}, fit: FIT_NO_FIT, reasons: "disk",
		},
		{
			name: "pending vm already observed is not counted twice",
			in: FitInput{LogicalProcessors: 4, Ratio: 1, MemoryTotalMB: 16384, StorageFreeBytes: -1,
				Observed: []structs.ServerVM{running(2, 8192, ip(7))},
				Pending:  []PendingVM{{LatticeVMID: 7, VMSpec: VMSpec{VCPU: 2, RAMMB: 8192, DiskGB: 80}}}},
			spec: VMSpec{VCPU: 2, RAMMB: 8192, DiskGB: 40}, fit: FIT_FITS,
		},
		{
			name: "stopped vms holding ram are listed",
			in: FitInput{LogicalProcessors: 8, Ratio: 4, MemoryTotalMB: 16384, StorageFreeBytes: -1,
				Observed: []structs.ServerVM{{HVID: "s", Name: "old", State: sp("Off"), VCPUs: 2, StartupMB: 12288}}},
			spec: VMSpec{VCPU: 2, RAMMB: 8192, DiskGB: 40}, fit: FIT_NO_FIT, reasons: "memory", stoppedN: 1,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := FitVM(c.in, c.spec)
			if r.Fit != c.fit {
				t.Fatalf("fit = %s (%+v)", r.Fit, r)
			}
			if c.shrink != nil && (r.ShrinkTo == nil || *r.ShrinkTo != *c.shrink) {
				t.Errorf("shrink_to = %+v, want %+v", r.ShrinkTo, c.shrink)
			}
			if c.reasons != "" && strings.Join(r.Reasons, ",") != c.reasons {
				t.Errorf("reasons = %v", r.Reasons)
			}
			if len(r.StoppedVMs) != c.stoppedN {
				t.Errorf("stopped = %+v", r.StoppedVMs)
			}
		})
	}
}

func TestValidateVMSpecAndPresets(t *testing.T) {
	for _, p := range VMPresets {
		if msg := ValidateVMSpec(p.VMSpec); msg != "" {
			t.Errorf("preset %s invalid: %s", p.Name, msg)
		}
	}
	if ValidateVMSpec(VMSpec{VCPU: 0, RAMMB: 4096, DiskGB: 40}) == "" || ValidateVMSpec(VMSpec{VCPU: 2, RAMMB: 4096, DiskGB: 10}) == "" {
		t.Error("bad spec accepted")
	}
	req := VMPlanRequest{Preset: "m", VMSpec: VMSpec{RAMMB: 16384}}
	if err := applyPreset(&req); err != nil || req.VCPU != 4 || req.RAMMB != 16384 || req.DiskGB != 80 {
		t.Errorf("preset = %+v %v", req, err)
	}
}

func TestSpecDriftAndHash(t *testing.T) {
	plan := planSpec{ServerID: 1, Image: "ubuntu-2404", VMSpec: VMSpec{VCPU: 2, RAMMB: 4096, DiskGB: 40}}
	if d := SpecDrift(plan, VMCreateRequest{PlanID: "p"}); len(d) != 0 {
		t.Errorf("no spec in request = %v", d)
	}
	if d := SpecDrift(plan, VMCreateRequest{VMSpec: VMSpec{VCPU: 2, RAMMB: 8192}}); strings.Join(d, ",") != "ram_mb" {
		t.Errorf("drift = %v", d)
	}
	other := plan
	other.DiskGB = 41
	if plan.hash() == other.hash() || plan.hash() != plan.hash() {
		t.Error("hash not spec-sensitive")
	}
}

func TestVMJobIDsAndNames(t *testing.T) {
	job := newVMJobID(12, vmOpSeedDetach)
	id, op, ok := ParseVMJobID(job)
	if !ok || id != 12 || op != vmOpSeedDetach {
		t.Errorf("parse(%s) = %d %s %v", job, id, op, ok)
	}
	for _, bad := range []string{"", "refresh-1", "vm-x-create-1", "vm-1-create", "srv-1-create-ab"} {
		if _, _, ok := ParseVMJobID(bad); ok {
			t.Errorf("%q parsed", bad)
		}
	}
	mac, err := RandomVMMAC()
	if err != nil || !strings.HasPrefix(mac, "00:15:5d:") || len(mac) != 17 {
		t.Errorf("mac = %s %v", mac, err)
	}
	if !ValidVMName("lattice-vm-1") || ValidVMName("Bad_Name") || ValidVMName("-x") {
		t.Error("name validation")
	}
	if u := newUUID(); len(u) != 36 || u[14] != '4' {
		t.Errorf("uuid = %s", u)
	}
}

func TestRedactConsole(t *testing.T) {
	tok := strings.Repeat("ab12", 24)
	out := RedactConsole([]string{"boot ok", "WORKER_TOKEN=" + tok, "runcmd: " + tok + " done", "WORKER_TOKEN: short"})
	if strings.Contains(out, tok) || strings.Contains(out, "short") || !strings.Contains(out, "boot ok") {
		t.Errorf("redacted = %q", out)
	}
}

func TestVMDriftAndOrphans(t *testing.T) {
	hv := sp("hv-1")
	online := structs.VM{ID: 1, ServerID: 1, Status: structs.VM_ONLINE, HVID: hv, VCPU: 2}
	cases := []struct {
		vm   structs.VM
		obs  *structs.ServerVM
		want string
	}{
		{online, &structs.ServerVM{State: sp("Running"), VCPUs: 2}, ""},
		{online, nil, "missing on host"},
		{online, &structs.ServerVM{State: sp("Off"), VCPUs: 2}, "online in lattice, off on host"},
		{online, &structs.ServerVM{State: sp("Running"), VCPUs: 4}, "vcpu 2 in lattice, 4 on host"},
		{structs.VM{Status: structs.VM_STOPPED, HVID: hv}, &structs.ServerVM{State: sp("Running")}, "stopped in lattice, running on host"},
		{structs.VM{Status: structs.VM_PROVISIONING}, nil, ""},
		{structs.VM{Status: structs.VM_DESTROYED, HVID: hv}, nil, ""},
	}
	for i, c := range cases {
		if got := VMDrift(c.vm, c.obs); got != c.want {
			t.Errorf("%d: drift = %q, want %q", i, got, c.want)
		}
	}
	vms := []structs.VM{{ID: 1, ServerID: 1, Status: structs.VM_ONLINE}, {ID: 2, ServerID: 1, Status: structs.VM_DESTROYED}}
	obs := []structs.ServerVM{{HVID: "a", LatticeVMID: ip(1)}, {HVID: "b", LatticeVMID: ip(2)}, {HVID: "c", LatticeVMID: ip(9)}, {HVID: "d"}}
	orph := VMOrphans(1, vms, obs)
	if len(orph) != 2 || orph[0].HVID != "b" || orph[1].HVID != "c" {
		t.Errorf("orphans = %+v", orph)
	}
}

func TestResizeDeltaAndStorage(t *testing.T) {
	d := ResizeDelta(VMSpec{VCPU: 4, RAMMB: 8192, DiskGB: 80}, VMSpec{VCPU: 2, RAMMB: 16384, DiskGB: 100})
	if d != (VMSpec{VCPU: 0, RAMMB: 8192, DiskGB: 20}) {
		t.Errorf("delta = %+v", d)
	}
}
