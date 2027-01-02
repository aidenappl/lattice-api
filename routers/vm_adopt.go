package routers

import (
	"net"
	"regexp"
	"strings"

	"github.com/aidenappl/lattice-api/structs"
)

// Adopted VMs (APL-1369): existing Hyper-V VMs Lattice did not build, brought
// under management by lattice-host's vm_adopt (the lattice-vm:<id> marker in
// their Notes). Lattice starts and stops them, drains their workers for
// patch runs and can release them again; it never resizes, rebuilds or
// destroys them: their disks and configuration are someone else's.

// ErrCodeVMAdopted refuses destroy, resize and retry of an adopted VM
// (data.code "vm_adopted").
const ErrCodeVMAdopted = 4115

// Bounds on what host_capacity may report per VM.
const (
	maxObservedIPs  = 16
	maxObservedMACs = 8
)

var reMACHex = regexp.MustCompile(`^[0-9a-f]{12}$`)

// NormalizeMAC turns Hyper-V's "00155D0A0B0C" (or any of -, :, . separated
// forms) into the vms.mac form "00:15:5d:0a:0b:0c"; ok false when it isn't
// 12 hex digits or is all zeros (an adapter without a MAC yet).
func NormalizeMAC(s string) (string, bool) {
	h := strings.ToLower(strings.NewReplacer("-", "", ":", "", ".", "", " ", "").Replace(s))
	if !reMACHex.MatchString(h) || h == "000000000000" {
		return "", false
	}
	return h[0:2] + ":" + h[2:4] + ":" + h[4:6] + ":" + h[6:8] + ":" + h[8:10] + ":" + h[10:12], true
}

// CleanObservedMACs normalises a host's MAC list: valid, unique, at most
// maxObservedMACs, in the host's order. nil in, nil out (not reported).
func CleanObservedMACs(in []string) []string {
	if in == nil {
		return nil
	}
	out := []string{}
	for _, m := range in {
		if n, ok := NormalizeMAC(m); ok && !containsStr(out, n) && len(out) < maxObservedMACs {
			out = append(out, n)
		}
	}
	return out
}

// CleanObservedIPs keeps valid, unique IP addresses (canonical form, no
// zone), at most maxObservedIPs. nil in, nil out.
func CleanObservedIPs(in []string) []string {
	if in == nil {
		return nil
	}
	out := []string{}
	for _, s := range in {
		ip := net.ParseIP(strings.TrimSpace(s))
		if ip == nil || ip.IsUnspecified() {
			continue
		}
		if c := ip.String(); !containsStr(out, c) && len(out) < maxObservedIPs {
			out = append(out, c)
		}
	}
	return out
}

var reNameSep = regexp.MustCompile(`[\s_-]+`)

// NormalizeAdoptName is how adopt compares a Hyper-V VM name with a worker's
// name or hostname label: lower case, "aplb " dropped from the front and
// "-worker" / " worker" from the end, spaces, dashes and underscores
// collapsed into one dash. "APLB Worker 1" and "worker-1", "Geo" and
// "geo-worker" both meet.
func NormalizeAdoptName(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.Trim(reNameSep.ReplaceAllString(s, "-"), "-")
	s = strings.TrimPrefix(s, "aplb-")
	if s != "worker" {
		s = strings.TrimSuffix(s, "-worker")
	}
	return s
}

// AdoptedRefusal is the 409 for an operation adopted VMs never get, or nil
// when vm was created by Lattice. op is destroy, resize or retry.
func AdoptedRefusal(vm *structs.VM, op string) *VMError {
	if vm == nil || !vm.Adopted() {
		return nil
	}
	msg := "an adopted vm can't be " + map[string]string{"destroy": "destroyed", "resize": "resized", "retry": "retried"}[op] +
		": lattice didn't build it; release it to stop managing it"
	return AgentDenied(409, ErrCodeVMAdopted, "vm_adopted", msg, map[string]any{"vm_id": vm.ID, "op": op})
}
