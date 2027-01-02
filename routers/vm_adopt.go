package routers

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/logger"
	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/responder"
	"github.com/aidenappl/lattice-api/socket"
	"github.com/aidenappl/lattice-api/structs"
	"github.com/gorilla/mux"
)

// Adopted VMs (APL-1369): existing Hyper-V VMs Lattice did not build, brought
// under management by lattice-host's vm_adopt (the lattice-vm:<id> marker in
// their Notes). Lattice starts and stops them, drains their workers for
// patch runs and can release them again; it never resizes, rebuilds or
// destroys them: their disks and configuration are someone else's.

// ErrCodeVMAdopted refuses destroy, resize and retry of an adopted VM
// (data.code "vm_adopted").
const ErrCodeVMAdopted = 4115

// VM job ops for adopt and release (job ids vm-<id>-adopt-<hex>).
const (
	vmOpAdopt   = "adopt"
	vmOpRelease = "release"
)

// Timing and reasons.
const (
	// VMAdoptWait is how long the adopt and release routes wait for the
	// host's answer (it takes seconds) before answering 202.
	VMAdoptWait = 30 * time.Second
	// VMAdoptTimeout fails an adopt the host never answered.
	VMAdoptTimeout = 10 * time.Minute
	// DestroyReasonReleased is vms.destroy_reason of a released VM;
	// DestroyReasonAdoptFailed of an adopt that never took.
	DestroyReasonReleased    = "released"
	DestroyReasonAdoptFailed = "adopt failed"
)

var reHVID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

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

// AdoptWorkerMatch is which worker an adopt binds and how it was found:
// explicit (worker_id), ip (the host reports a guest IP that is exactly one
// worker's ip_address), name (NormalizeAdoptName of the VM name equals
// exactly one worker's name or hostname label), none or ambiguous.
type AdoptWorkerMatch struct {
	WorkerID   *int   `json:"worker_id"`
	By         string `json:"by"`
	Candidates []int  `json:"candidates,omitempty"`
}

func hostLabel(h string) string {
	if i := strings.IndexByte(h, '.'); i >= 0 {
		return h[:i]
	}
	return h
}

// MatchAdoptWorker picks the worker for an adopted VM when none was named.
// Only active workers not already on a live VM (taken) count. An IP match
// wins; only when no worker has one of the VM's IPs is the name tried. One
// candidate binds; several bind nothing (ambiguous).
func MatchAdoptWorker(o structs.ServerVM, workers []structs.Worker, taken map[int]bool) AdoptWorkerMatch {
	var free []structs.Worker
	for _, w := range workers {
		if w.Active && !taken[w.ID] {
			free = append(free, w)
		}
	}
	pick := func(by string, ids []int) AdoptWorkerMatch {
		switch len(ids) {
		case 0:
			return AdoptWorkerMatch{By: "none"}
		case 1:
			id := ids[0]
			return AdoptWorkerMatch{WorkerID: &id, By: by}
		}
		return AdoptWorkerMatch{By: "ambiguous", Candidates: ids}
	}
	var byIP []int
	for _, w := range free {
		if w.IPAddress == nil {
			continue
		}
		if ip := net.ParseIP(strings.TrimSpace(*w.IPAddress)); ip != nil && containsStr(o.IPs, ip.String()) {
			byIP = append(byIP, w.ID)
		}
	}
	if len(byIP) > 0 {
		return pick("ip", byIP)
	}
	name := NormalizeAdoptName(o.Name)
	if name == "" {
		return AdoptWorkerMatch{By: "none"}
	}
	var byName []int
	for _, w := range free {
		if NormalizeAdoptName(w.Name) == name || NormalizeAdoptName(hostLabel(w.Hostname)) == name {
			byName = append(byName, w.ID)
		}
	}
	return pick("name", byName)
}

// AdoptHardware is what an adopted VM's row records that host_capacity's
// VM list may not: its MAC (the capacity's macs, else the first NIC in the
// latest host_metrics) and disk size (the sum of its disks' maximum sizes
// in host_metrics, rounded up to GiB; 0 when unknown). ok is false without
// a MAC.
func AdoptHardware(o structs.ServerVM, m *socket.HostMetricsVM) (diskGB int64, mac string, ok bool) {
	if len(o.MACs) > 0 {
		mac = o.MACs[0]
	}
	if m != nil {
		if mac == "" {
			for _, n := range m.NICs {
				if v, good := NormalizeMAC(n.MAC); good {
					mac = v
					break
				}
			}
		}
		var bytes int64
		for _, d := range m.Disks {
			if d.MaxBytes > 0 {
				bytes += d.MaxBytes
			} else {
				bytes += d.SizeBytes
			}
		}
		diskGB = (bytes + 1<<30 - 1) >> 30
	}
	return diskGB, mac, mac != ""
}

// adoptIP is the IP an adopted VM's row records: its bound worker's
// address, else the first IPv4 the host reports, else the first IP.
func adoptIP(o structs.ServerVM, w *structs.Worker) *string {
	if w != nil && w.IPAddress != nil && strings.TrimSpace(*w.IPAddress) != "" {
		ip := strings.TrimSpace(*w.IPAddress)
		return &ip
	}
	for _, s := range o.IPs {
		if ip := net.ParseIP(s); ip != nil && ip.To4() != nil {
			c := s
			return &c
		}
	}
	if len(o.IPs) > 0 {
		c := o.IPs[0]
		return &c
	}
	return nil
}

// adoptedStatus is an adopted VM's status from the host's power state.
func adoptedStatus(state string) string {
	if stateRunning(state) {
		return structs.VM_ONLINE
	}
	return structs.VM_STOPPED
}

func truncateName(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) > n {
		r = r[:n]
	}
	return string(r)
}

// ---- waiting for a VM job ----

// watchJob registers for a job's final host_job_status; call the returned
// func when done waiting. Register before sending, so the answer can't
// arrive first.
func (s *VMService) watchJob(job string) (<-chan socket.HostJobStatus, func()) {
	ch := make(chan socket.HostJobStatus, 1)
	s.mu.Lock()
	if s.waiters == nil {
		s.waiters = map[string]chan socket.HostJobStatus{}
	}
	s.waiters[job] = ch
	s.mu.Unlock()
	return ch, func() {
		s.mu.Lock()
		delete(s.waiters, job)
		s.mu.Unlock()
	}
}

// notifyJob hands a final status to whoever waits for it (after the VM row
// has been updated for it).
func (s *VMService) notifyJob(j socket.HostJobStatus) {
	s.mu.Lock()
	ch := s.waiters[j.JobID]
	delete(s.waiters, j.JobID)
	s.mu.Unlock()
	if ch != nil {
		select {
		case ch <- j:
		default:
		}
	}
}

func (s *VMService) adoptWait() time.Duration {
	if s.AdoptWait > 0 {
		return s.AdoptWait
	}
	return VMAdoptWait
}

// wait blocks until the job's final status or the adopt wait; ok is false
// on a timeout (the host may still answer: OnJobStatus applies it then).
func (s *VMService) wait(ctx context.Context, ch <-chan socket.HostJobStatus) (socket.HostJobStatus, bool) {
	t := time.NewTimer(s.adoptWait())
	defer t.Stop()
	select {
	case j := <-ch:
		return j, true
	case <-t.C:
	case <-ctx.Done():
	}
	return socket.HostJobStatus{}, false
}

// hostRefusal turns a failed vm_adopt/vm_release into the route's error.
func hostRefusal(op string, j socket.HostJobStatus) *VMError {
	msg := "the host refused vm_" + op + ": " + j.Error
	var d struct {
		Message string `json:"message"`
		Other   *int   `json:"other_lattice_vm_id"`
	}
	if json.Unmarshal(j.Detail, &d) == nil && d.Message != "" {
		msg += " (" + d.Message + ")"
	}
	data := map[string]any{"host_error": j.Error}
	if d.Other != nil {
		data["other_lattice_vm_id"] = *d.Other
	}
	switch j.Error {
	case socket.VMErrAlreadyAdopted:
		return &VMError{Status: 409, Message: msg, Data: data}
	case socket.VMErrNotFound:
		return &VMError{Status: 404, Message: msg, Data: data}
	case socket.VMErrBusy:
		return &VMError{Status: 409, Message: msg, Data: data}
	}
	return &VMError{Status: 502, Message: msg, Data: data}
}

// ---- adopt ----

// VMAdoptRequest is POST /admin/servers/{id}/vms/{hv_id}/adopt.
type VMAdoptRequest struct {
	// WorkerID binds this worker (the UI's picker); omitted, adopt matches
	// one by IP, then by name (MatchAdoptWorker), or binds none.
	WorkerID *int   `json:"worker_id"`
	Reason   string `json:"reason"`
}

// VMAdoptResult is what adopt did: the VM, how its worker was chosen, and
// whether the host has answered (false: 202, still waiting).
type VMAdoptResult struct {
	VM          *structs.VM      `json:"vm"`
	WorkerMatch AdoptWorkerMatch `json:"worker_match"`
	Done        bool             `json:"done"`
	Revived     bool             `json:"revived"`
}

// adoptTarget is everything Adopt checked before writing anything.
type adoptTarget struct {
	srv      *structs.Server
	observed structs.ServerVM
	revive   *structs.VM
	worker   *structs.Worker
	match    AdoptWorkerMatch
	diskGB   int64
	mac      string
}

func (s *VMService) observedVM(serverID int, hvID string) (*structs.ServerVM, error) {
	observed, err := query.ListServerVMs(db.DB, serverID)
	if err != nil {
		return nil, err
	}
	for i := range observed {
		if strings.EqualFold(observed[i].HVID, hvID) {
			return &observed[i], nil
		}
	}
	return nil, vmErr(404, "the server does not report a vm with that hv_id")
}

func (s *VMService) metricsVM(serverID int, hvID string) *socket.HostMetricsVM {
	if s.Live == nil {
		return nil
	}
	sample, ok := s.Live.Get(serverID)
	if !ok {
		return nil
	}
	for i := range sample.Metrics.VMs {
		if strings.EqualFold(sample.Metrics.VMs[i].HVID, hvID) {
			m := sample.Metrics.VMs[i]
			return &m
		}
	}
	return nil
}

// adoptWorker validates an explicit worker_id or matches one.
func (s *VMService) adoptWorker(o structs.ServerVM, req VMAdoptRequest, revive *structs.VM) (*structs.Worker, AdoptWorkerMatch, error) {
	live, err := query.ListVMs(db.DB, query.ListVMsFilter{})
	if err != nil {
		return nil, AdoptWorkerMatch{}, err
	}
	taken := map[int]int{}
	for _, v := range live {
		if v.WorkerID != nil && (revive == nil || v.ID != revive.ID) {
			taken[*v.WorkerID] = v.ID
		}
	}
	if req.WorkerID != nil {
		w, err := query.GetWorkerByID(db.DB, *req.WorkerID)
		if errors.Is(err, query.ErrNotFound) {
			return nil, AdoptWorkerMatch{}, vmErr(404, "worker not found")
		}
		if err != nil {
			return nil, AdoptWorkerMatch{}, err
		}
		if !w.Active {
			return nil, AdoptWorkerMatch{}, vmErr(409, "the worker is not active")
		}
		if vmID, ok := taken[w.ID]; ok {
			return nil, AdoptWorkerMatch{}, &VMError{Status: 409, Message: "the worker already runs on another lattice vm",
				Data: map[string]any{"vm_id": vmID}}
		}
		id := w.ID
		return w, AdoptWorkerMatch{WorkerID: &id, By: "explicit"}, nil
	}
	active := true
	workers, err := query.ListWorkers(db.DB, query.ListWorkersRequest{Active: &active, Limit: 500})
	if err != nil {
		return nil, AdoptWorkerMatch{}, err
	}
	busy := map[int]bool{}
	for id := range taken {
		busy[id] = true
	}
	m := MatchAdoptWorker(o, *workers, busy)
	if m.WorkerID == nil {
		return nil, m, nil
	}
	for i := range *workers {
		if (*workers)[i].ID == *m.WorkerID {
			w := (*workers)[i]
			return &w, m, nil
		}
	}
	return nil, AdoptWorkerMatch{By: "none"}, nil
}

// adoptCheck validates an adopt without writing anything.
func (s *VMService) adoptCheck(serverID int, hvID string, req VMAdoptRequest) (*adoptTarget, error) {
	if !reHVID.MatchString(hvID) {
		return nil, vmErr(400, "hv_id must be a hyper-v vm id (a guid)")
	}
	if strings.TrimSpace(req.Reason) == "" || len(req.Reason) > 512 {
		return nil, vmErr(400, "reason is required (at most 512 characters)")
	}
	srv, err := query.GetServerByID(db.DB, serverID)
	if err != nil {
		return nil, err
	}
	if !serverHyperVWritable(srv) {
		return nil, vmErr(409, "hyperv is not in the server's writable_modules")
	}
	if !s.HostHub.IsConnected(serverID) {
		return nil, vmErr(409, "the server is not connected")
	}
	o, err := s.observedVM(serverID, hvID)
	if err != nil {
		return nil, err
	}
	if live, err := query.GetLiveVMByHVID(db.DB, serverID, o.HVID); err == nil {
		return nil, &VMError{Status: 409, Message: "lattice already manages this vm", Data: map[string]any{"vm_id": live.ID}}
	} else if !errors.Is(err, query.ErrNotFound) {
		return nil, err
	}
	revive, err := query.GetReleasedAdoptedVM(db.DB, serverID, o.HVID)
	if errors.Is(err, query.ErrNotFound) {
		revive = nil
	} else if err != nil {
		return nil, err
	}
	// A marker is fine only when it is this VM's own earlier adoption (a
	// release or adopt whose answer came too late): adopting revives it.
	if o.LatticeVMID != nil && (revive == nil || revive.ID != *o.LatticeVMID) {
		return nil, &VMError{Status: 409, Message: "the vm already carries a lattice marker (lattice-vm:" + strconv.Itoa(*o.LatticeVMID) + ")",
			Data: map[string]any{"lattice_vm_id": *o.LatticeVMID}}
	}
	diskGB, mac, ok := AdoptHardware(*o, s.metricsVM(serverID, o.HVID))
	if !ok {
		return nil, vmErr(409, "the host has not reported this vm's mac yet; retry in a minute")
	}
	except := 0
	if revive != nil {
		except = revive.ID
	}
	if taken, err := query.MACTakenByOther(db.DB, mac, except); err != nil {
		return nil, err
	} else if taken {
		return nil, &VMError{Status: 409, Message: "another lattice vm already has this vm's mac", Data: map[string]any{"mac": mac}}
	}
	w, match, err := s.adoptWorker(*o, req, revive)
	if err != nil {
		return nil, err
	}
	return &adoptTarget{srv: srv, observed: *o, revive: revive, worker: w, match: match, diskGB: diskGB, mac: mac}, nil
}

// Adopt brings an existing Hyper-V VM under Lattice: a vms row (origin
// adopted), then vm_adopt writes its marker on the host. The answer binds
// the worker and makes the VM online or stopped. It waits up to
// VMAdoptWait for the host; Done false means the host had not answered yet.
func (s *VMService) Adopt(ctx context.Context, actor VMActor, serverID int, hvID string, req VMAdoptRequest) (*VMAdoptResult, error) {
	t, err := s.adoptCheck(serverID, hvID, req)
	if err != nil {
		return nil, err
	}
	r := query.AdoptVMRequest{ServerID: serverID, HVID: t.observed.HVID, Name: truncateName(t.observed.Name, 63), MAC: t.mac,
		IP: adoptIP(t.observed, t.worker), VCPU: t.observed.VCPUs, RAMMB: t.observed.StartupMB, DiskGB: t.diskGB,
		CreatedByUserID: actor.UserID, Reason: strings.TrimSpace(req.Reason), At: s.now()}
	if t.worker != nil {
		r.WorkerID = &t.worker.ID
	}
	if r.Name == "" {
		r.Name = t.observed.HVID
	}

	tx, err := db.DB.Begin()
	if err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			if rbErr := tx.Rollback(); rbErr != nil {
				logger.WarnCtx(ctx, "vm", "rollback failed", logger.F{"error": rbErr})
			}
		}
	}()
	if err := query.LockServer(tx, serverID); err != nil {
		return nil, err
	}
	// A concurrent adopt of the same VM waited on the lock above.
	if live, err := query.GetLiveVMByHVID(tx, serverID, t.observed.HVID); err == nil {
		return nil, &VMError{Status: 409, Message: "lattice already manages this vm", Data: map[string]any{"vm_id": live.ID}}
	}
	var id int
	if t.revive != nil {
		id = t.revive.ID
		r.JobID = newVMJobID(id, vmOpAdopt)
		if err := query.ReviveAdoptedVM(tx, id, r); err != nil {
			return nil, err
		}
	} else {
		if id, err = query.InsertAdoptedVM(tx, r, newUUID()); err != nil {
			return nil, err
		}
		r.JobID = newVMJobID(id, vmOpAdopt)
		if err := query.UpdateVM(tx, id, query.VMUpdate{JobID: &r.JobID}); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	committed = true

	ch, done := s.watchJob(r.JobID)
	defer done()
	if err := s.send(ctx, serverID, socket.MsgVMAdopt, socket.VMAdopt{JobID: r.JobID, HVID: t.observed.HVID, LatticeVMID: int64(id)}); err != nil {
		vm, _ := query.GetVM(db.DB, id)
		if vm != nil {
			s.failAdopt(ctx, vm, "could not send vm_adopt: "+err.Error())
		}
		return nil, vmErr(502, "could not send vm_adopt to the host")
	}
	s.step(ctx, id, query.VMStep{JobID: r.JobID, Op: vmOpAdopt, Status: "sent"})
	s.broadcast(id)
	res := &VMAdoptResult{WorkerMatch: t.match, Revived: t.revive != nil}
	j, answered := s.wait(ctx, ch)
	res.VM, err = query.GetVM(db.DB, id)
	if err != nil {
		return nil, err
	}
	if answered && j.Status == "failed" {
		return res, hostRefusal(vmOpAdopt, j)
	}
	res.Done = answered
	return res, nil
}

// completeAdopt applies a succeeded vm_adopt: the VM is online or stopped
// as the host reports it, and its worker is bound to the server.
func (s *VMService) completeAdopt(ctx context.Context, vm *structs.VM, j socket.HostJobStatus) {
	if vm.Status != structs.VM_PENDING {
		// Timed out (or was released) before the host answered: the marker
		// is on the host now, so it shows as a vm_orphan; adopting the VM
		// again revives this row.
		logger.WarnCtx(ctx, "vm", "vm_adopt answered after the adopt ended; adopt the vm again", logger.F{"vm_id": vm.ID, "status": vm.Status})
		return
	}
	var d struct {
		HVID           string `json:"hv_id"`
		State          string `json:"state"`
		AlreadyAdopted bool   `json:"already_adopted"`
	}
	_ = json.Unmarshal(j.Detail, &d) // a detail without fields keeps the observed state
	state := d.State
	if state == "" {
		if o, err := s.observedVM(vm.ServerID, derefStr(vm.HVID)); err == nil {
			state = derefStr(o.State)
		}
	}
	now := s.now()
	status, step := adoptedStatus(state), "adopted"
	u := query.VMUpdate{Status: &status, Step: &step, OnlineAt: &now, ClearError: true}
	if d.HVID != "" {
		u.HVID = &d.HVID
	}
	s.update(ctx, vm.ID, u)
	if vm.WorkerID != nil {
		if err := query.SetWorkerServer(db.DB, *vm.WorkerID, vm.ServerID); err != nil {
			logger.ErrorCtx(ctx, "vm", "could not bind the adopted vm's worker to its server", logger.F{"vm_id": vm.ID, "worker_id": *vm.WorkerID, "error": err})
		}
	}
	logger.EventCtx(ctx, logger.LevelInfo, "vm.adopted", "vm", "vm adopted", logger.F{
		"vm_id": vm.ID, "server_id": vm.ServerID, "hv_id": derefStr(vm.HVID), "name": vm.Name, "worker_id": derefInt(vm.WorkerID),
		"status": status, "already_adopted": d.AlreadyAdopted,
	})
}

// failAdopt ends an adopt that did not take: the row is destroyed with
// destroy_reason "adopt failed" (adopting again revives it).
func (s *VMService) failAdopt(ctx context.Context, vm *structs.VM, msg string) {
	status, reason, now := structs.VM_DESTROYED, DestroyReasonAdoptFailed, s.now()
	s.update(ctx, vm.ID, query.VMUpdate{Status: &status, Error: &msg, DestroyedAt: &now})
	if err := query.SetVMDestroyReason(db.DB, vm.ID, reason); err != nil {
		logger.WarnCtx(ctx, "vm", "could not record why the adopt failed", logger.F{"vm_id": vm.ID, "error": err})
	}
	logger.EventCtx(ctx, logger.LevelWarn, "vm.adopt_failed", "vm", "vm adopt failed", logger.F{
		"vm_id": vm.ID, "server_id": vm.ServerID, "hv_id": derefStr(vm.HVID), "error": msg,
	})
	s.broadcast(vm.ID)
}

// ---- release ----

// Release stops managing an adopted VM: vm_release removes its marker on
// the host (nothing else changes there), then the row is destroyed with
// destroy_reason "released" and its worker unbound from the server. The
// worker itself, its tokens and stacks are untouched. It waits like Adopt.
func (s *VMService) Release(ctx context.Context, vm *structs.VM) (done bool, err error) {
	if !vm.Adopted() {
		return false, vmErr(409, "only an adopted vm can be released; destroy a vm lattice created")
	}
	switch vm.Status {
	case structs.VM_DESTROYED:
		return false, vmErr(409, "the vm is already released")
	case structs.VM_PENDING:
		return false, vmErr(409, "the vm is still being adopted")
	}
	if vm.HVID == nil {
		return false, vmErr(409, "the vm has no hyper-v id")
	}
	if !s.HostHub.IsConnected(vm.ServerID) {
		return false, vmErr(409, "the server is not connected")
	}
	job := newVMJobID(vm.ID, vmOpRelease)
	if err := query.UpdateVM(db.DB, vm.ID, query.VMUpdate{JobID: &job}); err != nil {
		return false, err
	}
	ch, stop := s.watchJob(job)
	defer stop()
	if err := s.send(ctx, vm.ServerID, socket.MsgVMRelease, socket.VMAdopt{JobID: job, HVID: *vm.HVID, LatticeVMID: int64(vm.ID)}); err != nil {
		return false, vmErr(502, "could not send vm_release to the host")
	}
	s.step(ctx, vm.ID, query.VMStep{JobID: job, Op: vmOpRelease, Status: "sent"})
	s.broadcast(vm.ID)
	j, answered := s.wait(ctx, ch)
	if answered && j.Status == "failed" && j.Error != socket.VMErrNotFound {
		return true, hostRefusal(vmOpRelease, j)
	}
	return answered, nil
}

// finishRelease applies a succeeded vm_release (or vm_not_found: the VM is
// gone from the host, so nothing carries the marker).
func (s *VMService) finishRelease(ctx context.Context, vm *structs.VM) {
	status, step, now := structs.VM_DESTROYED, "released", s.now()
	s.update(ctx, vm.ID, query.VMUpdate{Status: &status, Step: &step, DestroyedAt: &now, ClearDrift: true, ClearError: true})
	if err := query.SetVMDestroyReason(db.DB, vm.ID, DestroyReasonReleased); err != nil {
		logger.WarnCtx(ctx, "vm", "could not record the release", logger.F{"vm_id": vm.ID, "error": err})
	}
	if vm.WorkerID != nil {
		if err := query.ClearWorkerServer(db.DB, *vm.WorkerID); err != nil {
			logger.ErrorCtx(ctx, "vm", "could not unbind the released vm's worker", logger.F{"vm_id": vm.ID, "worker_id": *vm.WorkerID, "error": err})
		}
	}
	logger.EventCtx(ctx, logger.LevelInfo, "vm.released", "vm", "vm released", logger.F{
		"vm_id": vm.ID, "server_id": vm.ServerID, "hv_id": derefStr(vm.HVID), "worker_id": derefInt(vm.WorkerID),
	})
}

// expireAdoptions fails adopts the host never answered (Tick).
func (s *VMService) expireAdoptions(ctx context.Context, now time.Time) {
	stuck, err := query.StuckAdoptions(db.DB, now.Add(-VMAdoptTimeout))
	if err != nil {
		logger.WarnCtx(ctx, "vm", "reconcile: stuck adoptions lookup failed", logger.F{"error": err})
		return
	}
	for i := range stuck {
		s.failAdopt(ctx, &stuck[i], "the host did not answer vm_adopt within 10 minutes")
	}
}

// ---- routes ----

// HandleAdoptVM POST /admin/servers/{id}/vms/{hv_id}/adopt {worker_id?,
// reason} (session admin). 201 with the adopted VM once the host answered,
// 202 while it hasn't (the VM is pending, step adopting).
func (s *VMService) HandleAdoptVM(w http.ResponseWriter, r *http.Request) {
	serverID, err := strconv.Atoi(mux.Vars(r)["id"])
	if err != nil || serverID <= 0 {
		responder.SendError(w, http.StatusBadRequest, "invalid server id")
		return
	}
	hvID := mux.Vars(r)["hv_id"]
	var req VMAdoptRequest
	if !decodeVMBody(w, r, &req) {
		return
	}
	actor := vmActor(r)
	res, err := s.Adopt(r.Context(), actor, serverID, hvID, req)
	extra := map[string]any{"server_id": serverID, "hv_id": hvID, "reason": strings.TrimSpace(req.Reason)}
	if res != nil {
		extra["worker_match"] = res.WorkerMatch.By
		if res.WorkerMatch.WorkerID != nil {
			extra["worker_id"] = *res.WorkerMatch.WorkerID
		}
		extra["revived"] = res.Revived
	}
	if err != nil {
		if res != nil && res.VM != nil {
			logAudit(r, "adopt", "vm", &res.VM.ID, vmAuditDetails(actor, "failed", extra))
		}
		denyVM(w, r, err, "adopt", nil, "failed to adopt vm")
		return
	}
	if !res.Done {
		logAudit(r, "adopt", "vm", &res.VM.ID, vmAuditDetails(actor, "requested", extra))
		responder.NewAccepted(w, res, "adopt sent; the host has not answered yet")
		return
	}
	logAudit(r, "adopt", "vm", &res.VM.ID, vmAuditDetails(actor, "adopted", extra))
	responder.NewCreated(w, res, "vm adopted")
}

// HandleReleaseVM POST /admin/vms/{id}/release {reason?} (session admin).
// 200 once the host removed the marker, 202 while it hasn't answered.
func (s *VMService) HandleReleaseVM(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Reason string `json:"reason"`
	}
	if !decodeVMBody(w, r, &body) {
		return
	}
	if len(body.Reason) > 512 {
		responder.SendError(w, http.StatusBadRequest, "reason must be at most 512 characters")
		return
	}
	vm, ok := vmOrError(w, r)
	if !ok {
		return
	}
	actor := vmActor(r)
	extra := map[string]any{"hv_id": derefStr(vm.HVID), "server_id": vm.ServerID, "worker_id": derefInt(vm.WorkerID)}
	if body.Reason != "" {
		extra["reason"] = strings.TrimSpace(body.Reason)
	}
	done, err := s.Release(r.Context(), vm)
	if err != nil {
		if done {
			logAudit(r, "release", "vm", &vm.ID, vmAuditDetails(actor, "failed", extra))
		}
		denyVM(w, r, err, "release", &vm.ID, "failed to release vm")
		return
	}
	if fresh, err := query.GetVM(db.DB, vm.ID); err == nil {
		vm = fresh
	}
	if !done {
		logAudit(r, "release", "vm", &vm.ID, vmAuditDetails(actor, "requested", extra))
		responder.NewAccepted(w, vm, "release sent; the host has not answered yet")
		return
	}
	logAudit(r, "release", "vm", &vm.ID, vmAuditDetails(actor, "released", extra))
	responder.New(w, vm, "vm released")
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
