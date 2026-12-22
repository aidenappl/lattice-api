package routers

import (
	"math"
	"strconv"
	"strings"

	"github.com/aidenappl/lattice-api/structs"
)

// ServerCapacitySummary is what a server can still take (APL-923). CPU is
// budgeted by overcommit: LPs × ratio vCPUs. RAM is not overcommitted: the
// host's total minus its reserve minus what every VM claims (the larger of
// its startup and assigned memory). Free values go negative when a host is
// already over budget, so that shows instead of reading as 0.
type ServerCapacitySummary struct {
	LogicalProcessors          int     `json:"logical_processors"`
	CPUOvercommitRatio         float64 `json:"cpu_overcommit_ratio"`
	VCPUBudget                 int     `json:"vcpu_budget"`
	VCPUAllocated              int     `json:"vcpu_allocated"`
	VCPUAllocatedManaged       int     `json:"vcpu_allocated_managed"`
	VCPUAllocatedUnmanaged     int     `json:"vcpu_allocated_unmanaged"`
	VCPUFree                   int     `json:"vcpu_free"`
	MemoryTotalMB              int64   `json:"memory_total_mb"`
	RAMReserveMB               int64   `json:"ram_reserve_mb"`
	MemoryAllocatedMB          int64   `json:"memory_allocated_mb"`
	MemoryAllocatedManagedMB   int64   `json:"memory_allocated_managed_mb"`
	MemoryAllocatedUnmanagedMB int64   `json:"memory_allocated_unmanaged_mb"`
	MemoryAllocatableMB        int64   `json:"memory_allocatable_mb"`
	VMCount                    int     `json:"vm_count"`
	ManagedVMCount             int     `json:"managed_vm_count"`
}

// vmMemoryMB is what a VM claims: the larger of startup and assigned (a
// running dynamic-memory VM can hold more than it started with; a stopped one
// still needs its startup memory to start).
func vmMemoryMB(v structs.ServerVM) int64 {
	if v.AssignedMB > v.StartupMB {
		return v.AssignedMB
	}
	return v.StartupMB
}

// ComputeServerCapacity applies the capacity math. ratio <= 0 is treated as 1.
func ComputeServerCapacity(lps int, ratio float64, memTotalMB, reserveMB int64, vms []structs.ServerVM) ServerCapacitySummary {
	if ratio <= 0 {
		ratio = 1
	}
	s := ServerCapacitySummary{
		LogicalProcessors:  lps,
		CPUOvercommitRatio: ratio,
		VCPUBudget:         int(math.Floor(float64(lps) * ratio)),
		MemoryTotalMB:      memTotalMB,
		RAMReserveMB:       reserveMB,
		VMCount:            len(vms),
	}
	for _, v := range vms {
		mem := vmMemoryMB(v)
		if v.Managed {
			s.ManagedVMCount++
			s.VCPUAllocatedManaged += v.VCPUs
			s.MemoryAllocatedManagedMB += mem
		} else {
			s.VCPUAllocatedUnmanaged += v.VCPUs
			s.MemoryAllocatedUnmanagedMB += mem
		}
	}
	s.VCPUAllocated = s.VCPUAllocatedManaged + s.VCPUAllocatedUnmanaged
	s.MemoryAllocatedMB = s.MemoryAllocatedManagedMB + s.MemoryAllocatedUnmanagedMB
	s.VCPUFree = s.VCPUBudget - s.VCPUAllocated
	s.MemoryAllocatableMB = memTotalMB - reserveMB - s.MemoryAllocatedMB
	return s
}

// ParseLatticeVMID reads "lattice-vm:<id>" out of a VM's Notes (the host
// parses it too; this is the API's check when the host sent none).
func ParseLatticeVMID(notes string) *int {
	const prefix = "lattice-vm:"
	i := strings.Index(notes, prefix)
	if i < 0 {
		return nil
	}
	rest := notes[i+len(prefix):]
	end := 0
	for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}
	if end == 0 {
		return nil
	}
	id, err := strconv.Atoi(rest[:end])
	if err != nil || id <= 0 {
		return nil
	}
	return &id
}
