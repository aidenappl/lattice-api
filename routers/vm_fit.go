package routers

import (
	"math"
	"strings"

	"github.com/aidenappl/lattice-api/structs"
)

// VM placement fit (APL-930). Pure: FitVM is table-tested and runs both at
// plan time and again inside the create transaction (with the server row
// locked), so two creates racing for the last slot cannot both land.

// Fit results.
const (
	FIT_FITS            = "fits"
	FIT_FITS_OVERCOMMIT = "fits_overcommit"
	FIT_NO_FIT          = "no_fit"
)

// VMSpec is what a VM asks for. REST calls it vcpu; the host protocol vcpus.
type VMSpec struct {
	VCPU   int   `json:"vcpu"`
	RAMMB  int64 `json:"ram_mb"`
	DiskGB int64 `json:"disk_gb"`
}

// VMPreset is a named size. Presets differ from the forecast's WorkerSizes
// only where APL-930 says so (L has 24 GB).
type VMPreset struct {
	Name string `json:"name"`
	VMSpec
}

var VMPresets = []VMPreset{
	{"S", VMSpec{VCPU: 2, RAMMB: 4096, DiskGB: 40}},
	{"M", VMSpec{VCPU: 4, RAMMB: 8192, DiskGB: 80}},
	{"L", VMSpec{VCPU: 8, RAMMB: 24576, DiskGB: 160}},
}

// PendingVM is a Lattice VM that holds capacity but the host may not report
// yet (pending/provisioning, not in the observed list).
type PendingVM struct {
	LatticeVMID int
	VMSpec
}

// FitInput is one server's state.
type FitInput struct {
	LogicalProcessors int
	Ratio             float64
	MemoryTotalMB     int64
	ReserveMB         int64
	Observed          []structs.ServerVM
	Pending           []PendingVM
	StorageFreeBytes  int64 // -1: unknown (no storage path or volume not reported)
}

// FitStoppedVM is a stopped VM whose memory counts against the host.
type FitStoppedVM struct {
	Name     string `json:"name"`
	HVID     string `json:"hv_id"`
	MemoryMB int64  `json:"memory_mb"`
	VCPUs    int    `json:"vcpus"`
	Managed  bool   `json:"managed"`
}

// FitResult is a placement verdict.
type FitResult struct {
	Fit           string         `json:"fit"`
	VCPUBudget    int            `json:"vcpu_budget"`
	VCPUAllocated int            `json:"vcpu_allocated"`
	VCPUFree      int            `json:"vcpu_free"`
	MemoryFreeMB  int64          `json:"memory_free_mb"`
	DiskFreeGB    *int64         `json:"disk_free_gb"`
	Reasons       []string       `json:"reasons,omitempty"`
	ShrinkTo      *VMSpec        `json:"shrink_to,omitempty"`
	StoppedVMs    []FitStoppedVM `json:"stopped_vms,omitempty"`
}

// Smallest VM worth suggesting as a shrink.
const (
	minShrinkVCPU  = 1
	minShrinkRAMMB = 2048
)

// FitVM places spec on one server.
func FitVM(in FitInput, spec VMSpec) FitResult {
	ratio := in.Ratio
	if ratio <= 0 {
		ratio = 1
	}
	observed := map[int]bool{}
	r := FitResult{VCPUBudget: int(math.Floor(float64(in.LogicalProcessors) * ratio))}
	memUsed := int64(0)
	for _, v := range in.Observed {
		r.VCPUAllocated += v.VCPUs
		memUsed += vmMemoryMB(v)
		if v.LatticeVMID != nil {
			observed[*v.LatticeVMID] = true
		}
		if st := strings.ToLower(derefStr(v.State)); st == "off" || st == "saved" {
			if m := vmMemoryMB(v); m > 0 {
				r.StoppedVMs = append(r.StoppedVMs, FitStoppedVM{Name: v.Name, HVID: v.HVID, MemoryMB: m, VCPUs: v.VCPUs, Managed: v.Managed})
			}
		}
	}
	pendingDisk := int64(0)
	for _, p := range in.Pending {
		pendingDisk += p.DiskGB // not on disk yet whether or not the host reports it
		if observed[p.LatticeVMID] {
			continue
		}
		r.VCPUAllocated += p.VCPU
		memUsed += p.RAMMB
	}
	r.VCPUFree = r.VCPUBudget - r.VCPUAllocated
	r.MemoryFreeMB = in.MemoryTotalMB - in.ReserveMB - memUsed
	diskOK := true
	if in.StorageFreeBytes >= 0 {
		d := in.StorageFreeBytes>>30 - pendingDisk
		r.DiskFreeGB = &d
		diskOK = spec.DiskGB <= d
	}

	cpuOK := spec.VCPU <= r.VCPUFree
	memOK := spec.RAMMB <= r.MemoryFreeMB
	switch {
	case cpuOK && memOK && diskOK:
		r.Fit = FIT_FITS
		if r.VCPUAllocated+spec.VCPU > in.LogicalProcessors {
			r.Fit = FIT_FITS_OVERCOMMIT
		}
		r.StoppedVMs = nil
		return r
	}
	r.Fit = FIT_NO_FIT
	if !cpuOK {
		r.Reasons = append(r.Reasons, "cpu")
	}
	if !memOK {
		r.Reasons = append(r.Reasons, "memory")
	}
	if !diskOK {
		r.Reasons = append(r.Reasons, "disk")
	}
	shrink := VMSpec{VCPU: min(spec.VCPU, r.VCPUFree), RAMMB: min(spec.RAMMB, r.MemoryFreeMB), DiskGB: spec.DiskGB}
	if r.DiskFreeGB != nil {
		shrink.DiskGB = min(spec.DiskGB, *r.DiskFreeGB)
	}
	if shrink.VCPU >= minShrinkVCPU && shrink.RAMMB >= minShrinkRAMMB && shrink.DiskGB >= 20 {
		r.ShrinkTo = &shrink
	}
	return r
}

// ValidateVMSpec bounds a request.
func ValidateVMSpec(s VMSpec) string {
	switch {
	case s.VCPU < 1 || s.VCPU > 64:
		return "vcpu must be 1-64"
	case s.RAMMB < 1024 || s.RAMMB > 512*1024 || s.RAMMB%2 != 0:
		return "ram_mb must be an even number from 1024 to 524288"
	case s.DiskGB < 20 || s.DiskGB > 4096:
		return "disk_gb must be 20-4096"
	}
	return ""
}
