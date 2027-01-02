package routers

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/healthscan"
	"github.com/aidenappl/lattice-api/logger"
	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/socket"
	"github.com/aidenappl/lattice-api/structs"
	"github.com/aidenappl/lattice-api/tools"
	"github.com/aidenappl/lattice-api/unifi"
	"github.com/aidenappl/lattice-api/vmseed"
)

// VM provisioning (APL-930). A VM is planned (fit checked, a 10-minute plan
// stored), created from its plan (allocation re-checked under the server's
// row lock, a pending worker record created), then provisioned: a worker
// token is minted, a UniFi fixed IP reserved (when configured), the NoCloud
// seed rendered and vm_create sent to the host. host_job_status reports drive
// the VM's status; the runner's first registration on its token makes it
// online. Inert until someone plans a VM on a server with hyperv writable.

// VMs is the process's VM service (set in init.go), used by the worker
// socket's registration handler and the anomalies endpoint.
var VMs *VMService

// Timing.
const (
	VMPlanTTL     = 10 * time.Minute
	VMJoinTimeout = 10 * time.Minute
	vmConsoleMax  = 64 << 10
)

// VMActor is who asked for a VM operation.
type VMActor struct {
	UserID       *int
	TokenID      *int
	AgentSession *string
	// IsToken is true when an API token authenticated the request; Scopes
	// are its scopes ("" = unrestricted legacy token).
	IsToken bool
	Scopes  string
}

// VMGuardRequest is one operation for the guard to judge.
type VMGuardRequest struct {
	Op     string // plan, create, start, stop, resize, retry, destroy
	Actor  VMActor
	Spec   *VMSpec // plan/create: the VM; resize: the new size
	Add    VMSpec  // capacity the op adds (create: the spec; resize: the growth)
	Image  string
	Ref    *string
	VM     *structs.VM // the existing VM (start, stop, resize, retry, destroy)
	Server *structs.Server
	// Fit and the server's budgets, when placement is known.
	Fit         string
	VCPUBudget  int
	RAMBudgetMB int64
	// Engine reads inside the caller's transaction when set.
	Engine db.Queryable
}

// VMGuard can refuse an operation before it happens. nil allows everything
// the route's role check allowed. AgentControls.Guard (APL-929) is the
// production guard: API-token scopes, quotas, host share, the kill switch,
// the rate limit and the circuit breaker.
type VMGuard func(ctx context.Context, req VMGuardRequest) error

// VMService provisions and tracks VMs.
type VMService struct {
	HostHub         *socket.HostHub
	AdminHub        *socket.AdminHub
	Unifi           *unifi.Client
	OrchestratorURL string
	SSHKeys         []string
	Guard           VMGuard
	Now             func() time.Time
	// Rotator rotates a VM's seed token after its runner joins (nil: no
	// rotation).
	Rotator *TokenRotator
	// Live is the servers' latest host_metrics (adopt reads a VM's disks and
	// NIC MACs from it; nil: unknown).
	Live *ServerLiveSamples
	// AdoptWait is how long adopt and release wait for the host's answer
	// before answering 202 (default VMAdoptWait).
	AdoptWait time.Duration

	mu        sync.Mutex
	anomalies []healthscan.Anomaly
	// waiters are requests waiting for a VM job's final status (job id ->
	// channel), filled by OnJobStatus.
	waiters map[string]chan socket.HostJobStatus
}

func (s *VMService) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// VMError is an error with the HTTP status a handler should answer with.
type VMError struct {
	Status  int
	Message string
	// Code is the response error_code (0 = 1000). Agent refusals use
	// 41xx with data.code naming the refusal (see AGENTS.md).
	Code int
	Data any
}

func (e *VMError) Error() string { return e.Message }

func vmErr(status int, msg string) *VMError { return &VMError{Status: status, Message: msg} }

// ---- names, MACs, job ids ----

var vmNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// ValidVMName is a DNS label (it becomes the hostname and worker name).
func ValidVMName(n string) bool { return vmNameRe.MatchString(n) }

// DefaultVMName is the Hyper-V and worker name of VM id.
func DefaultVMName(id int) string { return "lattice-vm-" + strconv.Itoa(id) }

// RandomVMMAC is a MAC in Hyper-V's 00:15:5D OUI.
func RandomVMMAC() (string, error) {
	b := make([]byte, 3)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return fmt.Sprintf("00:15:5d:%02x:%02x:%02x", b[0], b[1], b[2]), nil
}

func newVMJobID(vmID int, op string) string {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand does not fail on supported platforms; a fixed suffix
		// still yields a parseable id.
		return fmt.Sprintf("vm-%d-%s-%d", vmID, op, time.Now().UnixNano())
	}
	return fmt.Sprintf("vm-%d-%s-%s", vmID, op, hex.EncodeToString(b))
}

// ParseVMJobID splits "vm-<id>-<op>-<suffix>".
func ParseVMJobID(job string) (id int, op string, ok bool) {
	parts := strings.Split(job, "-")
	if len(parts) != 4 || parts[0] != "vm" {
		return 0, "", false
	}
	id, err := strconv.Atoi(parts[1])
	if err != nil || id <= 0 || parts[2] == "" {
		return 0, "", false
	}
	return id, parts[2], true
}

// VM job ops.
const (
	vmOpCreate     = "create"
	vmOpStart      = "start"
	vmOpStop       = "stop"
	vmOpResize     = "resize"
	vmOpDelete     = "delete"
	vmOpRedo       = "redo" // retry: delete the half-built VM, then create again
	vmOpConsole    = "console"
	vmOpSeedDetach = "seeddetach"
)

var (
	consoleHexRe   = regexp.MustCompile(`[0-9a-fA-F]{48,}`)
	consoleTokenRe = regexp.MustCompile(`(?i)(WORKER_TOKEN\s*[=:]\s*)\S+`)
)

// RedactConsole removes worker tokens (96 hex characters, or anything after
// WORKER_TOKEN=) from console lines and bounds the result.
func RedactConsole(lines []string) string {
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		l = consoleTokenRe.ReplaceAllString(l, "${1}[redacted]")
		l = consoleHexRe.ReplaceAllString(l, "[redacted]")
		out = append(out, l)
	}
	s := strings.Join(out, "\n")
	if len(s) > vmConsoleMax {
		s = s[len(s)-vmConsoleMax:]
	}
	return s
}

// ---- server state ----

func serverHyperVWritable(s *structs.Server) bool {
	var mods []string
	if json.Unmarshal(s.WritableModules, &mods) != nil {
		return false
	}
	for _, m := range mods {
		if m == "hyperv" {
			return true
		}
	}
	return false
}

// vmStorageFreeBytes is the free space of the reported volume holding path
// (longest matching prefix, case-insensitive), or -1 when unknown.
func vmStorageFreeBytes(path string, vols []socket.HostVolumeSpace) int64 {
	if path == "" {
		return -1
	}
	p := strings.ToLower(strings.ReplaceAll(path, "/", `\`))
	best, free := -1, int64(-1)
	for _, v := range vols {
		vp := strings.ToLower(strings.ReplaceAll(v.Path, "/", `\`))
		if vp != "" && strings.HasPrefix(p, vp) && len(vp) > best {
			best, free = len(vp), v.FreeBytes
		}
	}
	return free
}

// fitInput reads a server's capacity for FitVM. engine may be a tx holding
// the server lock.
func fitInput(engine db.Queryable, s *structs.Server) (FitInput, *socket.HostCapacity, error) {
	snap, err := query.GetServerCapacity(engine, s.ID)
	if err != nil {
		if errors.Is(err, query.ErrNotFound) {
			return FitInput{}, nil, vmErr(409, "server has not reported capacity yet")
		}
		return FitInput{}, nil, err
	}
	var c socket.HostCapacity
	if err := json.Unmarshal(snap.Data, &c); err != nil {
		return FitInput{}, nil, err
	}
	observed, err := query.ListServerVMs(engine, s.ID)
	if err != nil {
		return FitInput{}, nil, err
	}
	vms, err := query.ListVMs(engine, query.ListVMsFilter{ServerID: &s.ID, Statuses: []string{structs.VM_PENDING, structs.VM_PROVISIONING}})
	if err != nil {
		return FitInput{}, nil, err
	}
	in := FitInput{
		LogicalProcessors: c.LogicalProcessors, Ratio: s.CPUOvercommitRatio, MemoryTotalMB: c.MemoryTotalMB,
		ReserveMB: int64(s.RAMReserveMB), Observed: observed, StorageFreeBytes: -1,
	}
	if s.VMStoragePath != nil {
		in.StorageFreeBytes = vmStorageFreeBytes(*s.VMStoragePath, c.Storage)
	}
	for _, v := range vms {
		// An adopted VM still being adopted already runs on the host and is
		// in the observed list: counting it as pending would count it twice.
		if v.Adopted() {
			continue
		}
		in.Pending = append(in.Pending, PendingVM{LatticeVMID: v.ID, VMSpec: VMSpec{VCPU: v.VCPU, RAMMB: v.RAMMB, DiskGB: v.DiskGB}})
	}
	return in, &c, nil
}

// placeable reports why a server cannot take VMs at all ("" when it can).
func (s *VMService) placeable(srv *structs.Server) string {
	switch {
	case !serverHyperVWritable(srv):
		return "hyperv is not in the server's writable_modules"
	case srv.VMVSwitch == nil || *srv.VMVSwitch == "":
		return "the server has no vm_vswitch set"
	case !s.HostHub.IsConnected(srv.ID):
		return "the server is not connected"
	}
	return ""
}

// availableImages are the distinct image names a capacity report lists.
func availableImages(c *socket.HostCapacity) []string {
	var out []string
	if c == nil {
		return out
	}
	seen := map[string]bool{}
	for _, im := range c.Images {
		if im.Name != "" && !seen[im.Name] {
			seen[im.Name] = true
			out = append(out, im.Name)
		}
	}
	sort.Strings(out)
	return out
}

// ImageNotFound is the 4112 refusal: serverID nil for "auto" placement,
// available the images the server (or every eligible server) has.
func ImageNotFound(serverID *int, image string, available []string) *VMError {
	if available == nil {
		available = []string{}
	}
	msg := "the server has no image named " + image
	if serverID == nil {
		msg = "no eligible server has an image named " + image
	}
	return AgentDenied(400, ErrCodeImageNotFound, "image_not_found", msg,
		map[string]any{"server_id": serverID, "image": image, "available_images": available})
}

func imageKnown(c *socket.HostCapacity, image string) bool {
	if c == nil || len(c.Images) == 0 {
		return true // the host decides (image_not_found)
	}
	for _, im := range c.Images {
		if im.Name == image {
			return true
		}
	}
	return false
}

// ---- plan ----

// VMPlanRequest is POST /admin/vms/plan. ServerID is a number or "auto".
type VMPlanRequest struct {
	ServerID json.RawMessage `json:"server_id"`
	Image    string          `json:"image"`
	Preset   string          `json:"preset,omitempty"`
	Name     string          `json:"name,omitempty"`
	VMSpec
}

// planSpec is what a plan pins; its hash detects drift at create.
type planSpec struct {
	ServerID int    `json:"server_id"`
	Image    string `json:"image"`
	Name     string `json:"name,omitempty"`
	VMSpec
}

func (p planSpec) hash() string {
	b, _ := json.Marshal(p) // fixed struct of strings and ints
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// VMPlacementOption is another server's verdict for the same spec.
type VMPlacementOption struct {
	ServerID   int    `json:"server_id"`
	ServerName string `json:"server_name"`
	Fit        string `json:"fit"`
}

// VMAlternatives is what to try when the spec does not fit.
type VMAlternatives struct {
	ShrinkTo   *VMSpec             `json:"shrink_to,omitempty"`
	Servers    []VMPlacementOption `json:"servers,omitempty"`
	StoppedVMs []FitStoppedVM      `json:"stopped_vms,omitempty"`
}

// VMPlanResponse answers a plan. PlanID is nil when nothing fits.
type VMPlanResponse struct {
	PlanID       *string            `json:"plan_id"`
	Fit          string             `json:"fit"`
	Placement    *VMPlacementOption `json:"placement"`
	Detail       FitResult          `json:"detail"`
	Alternatives VMAlternatives     `json:"alternatives"`
	Spec         planSpec           `json:"spec"`
	ExpiresAt    *time.Time         `json:"expires_at"`
}

func applyPreset(req *VMPlanRequest) error {
	if req.Preset == "" {
		return nil
	}
	for _, p := range VMPresets {
		if strings.EqualFold(p.Name, req.Preset) {
			if req.VCPU == 0 {
				req.VCPU = p.VCPU
			}
			if req.RAMMB == 0 {
				req.RAMMB = p.RAMMB
			}
			if req.DiskGB == 0 {
				req.DiskGB = p.DiskGB
			}
			return nil
		}
	}
	return vmErr(400, "preset must be S, M or L")
}

// betterFit orders candidate placements: fits before overcommit, then the
// most free memory.
func betterFit(a, b FitResult) bool {
	rank := func(f string) int {
		switch f {
		case FIT_FITS:
			return 0
		case FIT_FITS_OVERCOMMIT:
			return 1
		}
		return 2
	}
	if rank(a.Fit) != rank(b.Fit) {
		return rank(a.Fit) < rank(b.Fit)
	}
	return a.MemoryFreeMB > b.MemoryFreeMB
}

// Plan checks a spec against one server or all of them and stores a plan
// when it fits.
func (s *VMService) Plan(ctx context.Context, actor VMActor, req VMPlanRequest) (*VMPlanResponse, error) {
	if err := applyPreset(&req); err != nil {
		return nil, err
	}
	if msg := ValidateVMSpec(req.VMSpec); msg != "" {
		return nil, vmErr(400, msg)
	}
	if req.Image == "" || len(req.Image) > 128 {
		return nil, vmErr(400, "image is required")
	}
	if req.Name != "" {
		if !ValidVMName(req.Name) {
			return nil, vmErr(400, "name must be a lowercase DNS label")
		}
		taken, err := query.VMNameTaken(db.DB, req.Name)
		if err != nil {
			return nil, err
		}
		if taken {
			return nil, vmErr(409, "a vm or worker already uses that name")
		}
	}
	if err := s.guard(ctx, VMGuardRequest{Op: "plan", Actor: actor, Spec: &req.VMSpec, Add: req.VMSpec, Image: req.Image}); err != nil {
		return nil, err
	}
	auto := false
	explicit := 0
	raw := strings.TrimSpace(string(req.ServerID))
	switch {
	case raw == "" || raw == "null" || raw == `"auto"`:
		auto = true
	default:
		if err := json.Unmarshal(req.ServerID, &explicit); err != nil || explicit <= 0 {
			return nil, vmErr(400, `server_id must be a server id or "auto"`)
		}
	}

	servers, err := query.ListServers(db.DB)
	if err != nil {
		return nil, err
	}
	type cand struct {
		srv structs.Server
		fit FitResult
	}
	var cands []cand
	var chosen *cand
	imageMisses := map[string]bool{} // union of images on servers skipped for lacking it
	missed := 0
	for _, srv := range servers {
		srv := srv
		if !auto && srv.ID == explicit {
			if why := s.placeable(&srv); why != "" {
				return nil, vmErr(409, why)
			}
		} else if s.placeable(&srv) != "" {
			continue
		}
		if actor.IsToken && !srv.AgentProvisioningEnabled {
			if srv.ID == explicit {
				return nil, AgentDenied(403, ErrCodeProvisioningDisabled, "provisioning_disabled", "agent provisioning is off on this server",
					map[string]any{"scope": "server", "server_id": srv.ID})
			}
			continue
		}
		in, capRep, err := fitInput(db.DB, &srv)
		if err != nil {
			var ve *VMError
			if errors.As(err, &ve) && auto {
				continue
			}
			if srv.ID != explicit {
				continue
			}
			return nil, err
		}
		if !imageKnown(capRep, req.Image) {
			avail := availableImages(capRep)
			if srv.ID == explicit {
				id := srv.ID
				return nil, ImageNotFound(&id, req.Image, avail)
			}
			missed++
			for _, n := range avail {
				imageMisses[n] = true
			}
			continue
		}
		c := cand{srv: srv, fit: FitVM(in, req.VMSpec)}
		cands = append(cands, c)
		if srv.ID == explicit {
			chosen = &cands[len(cands)-1]
		}
	}
	if !auto && chosen == nil {
		return nil, vmErr(404, "server not found")
	}
	if auto {
		if len(cands) == 0 {
			if missed > 0 {
				union := make([]string, 0, len(imageMisses))
				for n := range imageMisses {
					union = append(union, n)
				}
				sort.Strings(union)
				return nil, ImageNotFound(nil, req.Image, union)
			}
			return nil, vmErr(409, "no connected server has hyperv writable, a vm_vswitch and the image")
		}
		sort.SliceStable(cands, func(i, j int) bool { return betterFit(cands[i].fit, cands[j].fit) })
		chosen = &cands[0]
	}

	if chosen.fit.Fit != FIT_NO_FIT {
		in, _, ferr := fitInput(db.DB, &chosen.srv)
		if ferr != nil {
			return nil, ferr
		}
		if err := s.guard(ctx, VMGuardRequest{Op: "plan", Actor: actor, Spec: &req.VMSpec, Add: req.VMSpec, Image: req.Image,
			Server: &chosen.srv, Fit: chosen.fit.Fit, VCPUBudget: chosen.fit.VCPUBudget, RAMBudgetMB: in.MemoryTotalMB - in.ReserveMB}); err != nil {
			return nil, err
		}
	}
	spec := planSpec{ServerID: chosen.srv.ID, Image: req.Image, Name: req.Name, VMSpec: req.VMSpec}
	resp := &VMPlanResponse{
		Fit: chosen.fit.Fit, Detail: chosen.fit, Spec: spec,
		Placement: &VMPlacementOption{ServerID: chosen.srv.ID, ServerName: chosen.srv.Name, Fit: chosen.fit.Fit},
	}
	for _, c := range cands {
		if c.srv.ID != chosen.srv.ID && c.fit.Fit != FIT_NO_FIT {
			resp.Alternatives.Servers = append(resp.Alternatives.Servers, VMPlacementOption{ServerID: c.srv.ID, ServerName: c.srv.Name, Fit: c.fit.Fit})
		}
	}
	if chosen.fit.Fit == FIT_NO_FIT {
		resp.Alternatives.ShrinkTo = chosen.fit.ShrinkTo
		resp.Alternatives.StoppedVMs = chosen.fit.StoppedVMs
	} else {
		id := newUUID()
		exp := s.now().Add(VMPlanTTL)
		specJSON, err := json.Marshal(spec)
		if err != nil {
			return nil, err
		}
		if err := query.InsertVMPlan(db.DB, structs.VMPlan{PlanID: id, SpecHash: spec.hash(), Spec: specJSON,
			ServerID: spec.ServerID, Fit: chosen.fit.Fit, CreatedByUserID: actor.UserID, CreatedByTokenID: actor.TokenID,
			ExpiresAt: exp}); err != nil {
			return nil, err
		}
		resp.PlanID, resp.ExpiresAt = &id, &exp
	}
	logger.EventCtx(ctx, logger.LevelInfo, "vm.plan", "vm", "vm planned", logger.F{
		"server_id": spec.ServerID, "fit": resp.Fit, "vcpu": spec.VCPU, "ram_mb": spec.RAMMB, "disk_gb": spec.DiskGB,
		"image": spec.Image, "auto": auto,
	})
	return resp, nil
}

func newUUID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand failing is unrecoverable
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// ---- create ----

// VMCreateRequest is POST /admin/vms. The spec fields are optional; when
// given they must match the plan (spec drift is refused).
type VMCreateRequest struct {
	PlanID string  `json:"plan_id"`
	Reason string  `json:"reason"`
	Ref    *string `json:"ref"`
	Image  string  `json:"image,omitempty"`
	Name   string  `json:"name,omitempty"`
	VMSpec
}

// SpecDrift compares the optional spec in a create request with the plan's.
func SpecDrift(plan planSpec, req VMCreateRequest) []string {
	var d []string
	if req.Image != "" && req.Image != plan.Image {
		d = append(d, "image")
	}
	if req.Name != "" && req.Name != plan.Name {
		d = append(d, "name")
	}
	if req.VCPU != 0 && req.VCPU != plan.VCPU {
		d = append(d, "vcpu")
	}
	if req.RAMMB != 0 && req.RAMMB != plan.RAMMB {
		d = append(d, "ram_mb")
	}
	if req.DiskGB != 0 && req.DiskGB != plan.DiskGB {
		d = append(d, "disk_gb")
	}
	return d
}

// Create turns a plan into a VM. created is false when the plan already
// produced one (idempotent: the same VM comes back).
func (s *VMService) Create(ctx context.Context, actor VMActor, req VMCreateRequest) (vm *structs.VM, created bool, err error) {
	if req.PlanID == "" {
		return nil, false, vmErr(400, "plan_id is required")
	}
	if strings.TrimSpace(req.Reason) == "" || len(req.Reason) > 512 {
		return nil, false, vmErr(400, "reason is required (at most 512 characters)")
	}
	if existing, err := query.GetVMByPlan(db.DB, req.PlanID); err == nil {
		return existing, false, nil
	} else if !errors.Is(err, query.ErrNotFound) {
		return nil, false, err
	}
	plan, err := query.GetVMPlan(db.DB, req.PlanID)
	if errors.Is(err, query.ErrNotFound) {
		return nil, false, vmErr(404, "plan not found")
	}
	if err != nil {
		return nil, false, err
	}
	var spec planSpec
	if err := json.Unmarshal(plan.Spec, &spec); err != nil {
		return nil, false, err
	}
	if spec.hash() != plan.SpecHash {
		return nil, false, vmErr(409, "plan is corrupt; plan again")
	}
	if d := SpecDrift(spec, req); len(d) > 0 {
		return nil, false, AgentDenied(409, ErrCodeSpecDrift, "spec_drift", "spec differs from the plan: "+strings.Join(d, ", "),
			map[string]any{"drift": d, "plan": spec})
	}
	if s.now().After(plan.ExpiresAt) {
		return nil, false, AgentDenied(410, ErrCodePlanExpired, "plan_expired", "plan expired; plan again",
			map[string]any{"expired_at": plan.ExpiresAt})
	}
	srv, err := query.GetServerByID(db.DB, spec.ServerID)
	if err != nil {
		return nil, false, err
	}
	if why := s.placeable(srv); why != "" {
		return nil, false, vmErr(409, why)
	}

	tx, err := db.DB.Begin()
	if err != nil {
		return nil, false, err
	}
	defer func() {
		if err != nil {
			if rbErr := tx.Rollback(); rbErr != nil {
				logger.WarnCtx(ctx, "vm", "rollback failed", logger.F{"error": rbErr})
			}
		}
	}()
	// A token's creates are serialised on its api_tokens row, so two
	// concurrent creates cannot both fit under its quota.
	if actor.TokenID != nil {
		if err = query.LockAPIToken(tx, *actor.TokenID); err != nil {
			return nil, false, err
		}
	}
	if err = query.LockServer(tx, spec.ServerID); err != nil {
		return nil, false, err
	}
	// A concurrent create of the same plan waited on the lock above.
	if existing, gerr := query.GetVMByPlan(tx, req.PlanID); gerr == nil {
		if err = tx.Commit(); err != nil {
			return nil, false, err
		}
		return existing, false, nil
	}
	in, _, err := fitInput(tx, srv)
	if err != nil {
		return nil, false, err
	}
	fit := FitVM(in, spec.VMSpec)
	if fit.Fit == FIT_NO_FIT {
		err = &VMError{Status: 409, Message: "no longer fits on the server; plan again", Data: fit}
		return nil, false, err
	}
	if err = s.guard(ctx, VMGuardRequest{Op: "create", Actor: actor, Spec: &spec.VMSpec, Add: spec.VMSpec, Image: spec.Image,
		Ref: req.Ref, Server: srv, Fit: fit.Fit, VCPUBudget: fit.VCPUBudget, RAMBudgetMB: in.MemoryTotalMB - in.ReserveMB,
		Engine: tx}); err != nil {
		return nil, false, err
	}
	name := spec.Name
	if name != "" {
		var taken bool
		if taken, err = query.VMNameTaken(tx, name); err != nil {
			return nil, false, err
		}
		if taken {
			err = vmErr(409, "a vm or worker already uses that name")
			return nil, false, err
		}
	}
	var mac string
	for i := 0; i < 5; i++ {
		if mac, err = RandomVMMAC(); err != nil {
			return nil, false, err
		}
		var taken bool
		if taken, err = query.MACTaken(tx, mac); err != nil {
			return nil, false, err
		}
		if !taken {
			break
		}
		mac = ""
	}
	if mac == "" {
		err = errors.New("could not pick a free mac")
		return nil, false, err
	}
	reason := strings.TrimSpace(req.Reason)
	var id int
	id, err = query.InsertVM(tx, query.InsertVMRequest{ServerID: spec.ServerID, Image: spec.Image, MAC: mac,
		PlanID: req.PlanID, VCPU: spec.VCPU, RAMMB: spec.RAMMB, DiskGB: spec.DiskGB,
		CreatedByUserID: actor.UserID, CreatedByTokenID: actor.TokenID, AgentSession: actor.AgentSession,
		Reason: &reason, Ref: req.Ref})
	if err != nil {
		return nil, false, err
	}
	if name == "" {
		name = DefaultVMName(id)
	}
	var worker *structs.Worker
	worker, err = query.CreateWorker(tx, query.CreateWorkerRequest{Name: name, Hostname: name})
	if err != nil {
		return nil, false, err
	}
	if err = query.SetVMIdentity(tx, id, name, worker.ID); err != nil {
		return nil, false, err
	}
	if err = query.SetWorkerServer(tx, worker.ID, spec.ServerID); err != nil {
		return nil, false, err
	}
	if err = tx.Commit(); err != nil {
		return nil, false, err
	}
	logger.EventCtx(ctx, logger.LevelInfo, "vm.create", "vm", "vm created", logger.F{
		"vm_id": id, "server_id": spec.ServerID, "worker_id": worker.ID, "fit": fit.Fit, "vcpu": spec.VCPU,
		"ram_mb": spec.RAMMB, "disk_gb": spec.DiskGB, "image": spec.Image,
	})
	bg := context.WithoutCancel(ctx)
	go func() {
		defer logger.Recover("vm", logger.F{"vm_id": id})
		s.provision(bg, id)
	}()
	vm, err = query.GetVM(db.DB, id)
	return vm, true, err
}

// provision mints the VM's worker token, reserves its IP, renders the seed
// and sends vm_create. Failures mark the VM failed.
func (s *VMService) provision(ctx context.Context, id int) {
	vm, err := query.GetVM(db.DB, id)
	if err != nil {
		logger.ErrorCtx(ctx, "vm", "provision: vm not found", logger.F{"vm_id": id, "error": err})
		return
	}
	srv, err := query.GetServerByID(db.DB, vm.ServerID)
	if err != nil {
		s.fail(ctx, vm, "server not found")
		return
	}
	if vm.WorkerID == nil {
		s.fail(ctx, vm, "vm has no worker record")
		return
	}
	if err := query.DeactivateWorkerTokens(db.DB, *vm.WorkerID); err != nil {
		s.fail(ctx, vm, "could not revoke old worker tokens")
		return
	}
	if s.Rotator != nil {
		s.Rotator.Forget(*vm.WorkerID)
	}
	plaintext, hash, err := tools.GenerateToken()
	if err != nil {
		s.fail(ctx, vm, "could not mint a worker token")
		return
	}
	wt, err := query.CreateWorkerToken(db.DB, query.CreateWorkerTokenRequest{WorkerID: *vm.WorkerID, Name: "vm seed (attempt " + strconv.Itoa(vm.Attempt) + ")", TokenHash: hash})
	if err != nil {
		s.fail(ctx, vm, "could not store the worker token")
		return
	}
	upd := query.VMUpdate{WorkerTokenID: &wt.ID, ClearTokenRotation: true}
	if s.Unifi != nil && vm.UnifiReservation == nil {
		used, err := s.liveVMIPs(vm.ID)
		if err != nil {
			s.fail(ctx, vm, "could not list vm ips")
			return
		}
		res, err := s.Unifi.Reserve(ctx, vm.MAC, vm.Name, used)
		if err != nil {
			s.fail(ctx, vm, "unifi reservation failed: "+err.Error())
			return
		}
		upd.IP, upd.UnifiReservation = &res.IP, &res.ID
	}
	seed, err := vmseed.Render(vmseed.Input{Hostname: vm.Name, SSHAuthorizedKeys: s.SSHKeys, OrchestratorURL: s.OrchestratorURL,
		WorkerToken: plaintext, WorkerName: vm.Name, InstanceID: fmt.Sprintf("%s-%d", vm.Name, vm.Attempt), MAC: vm.MAC})
	if err != nil {
		s.fail(ctx, vm, "seed render failed: "+err.Error())
		return
	}
	job := newVMJobID(vm.ID, vmOpCreate)
	payload := socket.VMCreate{JobID: job, LatticeVMID: int64(vm.ID), Name: vm.Name, VCPUs: vm.VCPU, RAMMB: vm.RAMMB,
		DiskGB: vm.DiskGB, Image: vm.Image, VSwitch: derefStr(srv.VMVSwitch), MAC: vm.MAC,
		StoragePath: derefStr(srv.VMStoragePath), Seed: socket.VMSeed{UserData: seed.UserData, MetaData: seed.MetaData, NetworkConfig: seed.NetworkConfig}}
	now := s.now()
	status, empty := structs.VM_PROVISIONING, ""
	upd.Status, upd.JobID, upd.ProvisioningAt, upd.Step, upd.ClearError = &status, &job, &now, &empty, true
	if err := query.UpdateVM(db.DB, vm.ID, upd); err != nil {
		s.fail(ctx, vm, "could not record provisioning")
		return
	}
	if err := s.send(ctx, vm.ServerID, socket.MsgVMCreate, payload); err != nil {
		s.fail(ctx, vm, "could not send vm_create: "+err.Error())
		return
	}
	s.step(ctx, vm.ID, query.VMStep{JobID: job, Op: vmOpCreate, Status: "sent"})
	s.broadcast(vm.ID)
}

func (s *VMService) liveVMIPs(except int) ([]string, error) {
	vms, err := query.ListVMs(db.DB, query.ListVMsFilter{})
	if err != nil {
		return nil, err
	}
	var out []string
	for _, v := range vms {
		if v.ID != except && v.IP != nil {
			out = append(out, *v.IP)
		}
	}
	return out, nil
}

// send marshals a typed payload into a host command.
func (s *VMService) send(ctx context.Context, serverID int, msgType string, payload any) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return err
	}
	return s.HostHub.SendJSONToHost(serverID, socket.NewCommand(ctx, msgType, m))
}

func (s *VMService) step(ctx context.Context, id int, st query.VMStep) {
	if st.At.IsZero() {
		st.At = s.now()
	}
	if err := query.AppendVMStep(db.DB, id, st); err != nil {
		logger.WarnCtx(ctx, "vm", "could not record vm step", logger.F{"vm_id": id, "error": err})
	}
}

func (s *VMService) update(ctx context.Context, id int, u query.VMUpdate) {
	if err := query.UpdateVM(db.DB, id, u); err != nil {
		logger.ErrorCtx(ctx, "vm", "vm update failed", logger.F{"vm_id": id, "error": err})
	}
}

func (s *VMService) broadcast(id int) {
	if s.AdminHub != nil {
		s.AdminHub.BroadcastJSON(map[string]any{"type": "vm_updated", "vm_id": id})
	}
}

// fail marks a VM failed, revokes its worker token (so a late runner cannot
// join) and asks the host for the console tail.
func (s *VMService) fail(ctx context.Context, vm *structs.VM, msg string) {
	status := structs.VM_FAILED
	failedAt := s.now()
	s.update(ctx, vm.ID, query.VMUpdate{Status: &status, Error: &msg, FailedAt: &failedAt})
	if vm.WorkerID != nil {
		if err := query.DeactivateWorkerTokens(db.DB, *vm.WorkerID); err != nil {
			logger.ErrorCtx(ctx, "vm", "could not revoke failed vm's worker token", logger.F{"vm_id": vm.ID, "error": err})
		}
	}
	logger.EventCtx(ctx, logger.LevelError, "vm.failed", "vm", "vm provisioning failed", logger.F{
		"vm_id": vm.ID, "server_id": vm.ServerID, "error": msg, "step": derefStr(vm.Step),
	})
	s.requestConsole(ctx, vm)
	s.broadcast(vm.ID)
}

func (s *VMService) requestConsole(ctx context.Context, vm *structs.VM) {
	if !s.HostHub.IsConnected(vm.ServerID) {
		return
	}
	if err := s.send(ctx, vm.ServerID, socket.MsgVMConsole, socket.VMConsole{JobID: newVMJobID(vm.ID, vmOpConsole), LatticeVMID: int64(vm.ID), Lines: 200}); err != nil {
		logger.WarnCtx(ctx, "vm", "could not request vm console", logger.F{"vm_id": vm.ID, "error": err})
	}
}

// ---- host reports ----

// OnJobStatus applies a host_job_status for a VM job. It reports false when
// the job is not a VM job.
func (s *VMService) OnJobStatus(ctx context.Context, serverID int, j socket.HostJobStatus) bool {
	id, op, ok := ParseVMJobID(j.JobID)
	if !ok {
		return false
	}
	vm, err := query.GetVM(db.DB, id)
	if err != nil || vm.ServerID != serverID {
		logger.WarnCtx(ctx, "vm", "job status for an unknown vm", logger.F{"vm_id": id, "server_id": serverID, "job_id": j.JobID})
		return true
	}
	switch op {
	case vmOpConsole:
		if j.Status == "succeeded" {
			var res socket.VMConsoleResult
			if err := json.Unmarshal(j.Detail, &res); err == nil {
				tail := RedactConsole(res.Lines)
				s.update(ctx, id, query.VMUpdate{ConsoleTail: &tail})
				s.broadcast(id)
			}
		}
		return true
	case vmOpSeedDetach:
		if j.Status == "failed" {
			logger.WarnCtx(ctx, "vm", "seed detach failed", logger.F{"vm_id": id, "error": j.Error})
		}
		s.step(ctx, id, query.VMStep{JobID: j.JobID, Op: op, Step: j.Step, Status: j.Status, Error: j.Error})
		return true
	}
	if vm.JobID == nil || *vm.JobID != j.JobID {
		return true // superseded job
	}
	s.step(ctx, id, query.VMStep{JobID: j.JobID, Op: op, Step: j.Step, Status: j.Status, Error: j.Error})
	switch j.Status {
	case "running":
		if j.Step != "" {
			step := j.Step
			s.update(ctx, id, query.VMUpdate{Step: &step})
		}
	case "succeeded":
		s.onSucceeded(ctx, vm, op, j)
	case "failed":
		s.onFailed(ctx, vm, op, j)
	}
	if j.Status == "succeeded" || j.Status == "failed" {
		// adopt and release wait for their answer (after the row changed).
		s.notifyJob(j)
	}
	s.broadcast(id)
	return true
}

func (s *VMService) onSucceeded(ctx context.Context, vm *structs.VM, op string, j socket.HostJobStatus) {
	switch op {
	case vmOpCreate:
		var res socket.VMCreateResult
		u := query.VMUpdate{}
		if json.Unmarshal(j.Detail, &res) == nil && res.HVID != "" {
			u.HVID = &res.HVID
		}
		step := "awaiting_join"
		u.Step = &step
		s.update(ctx, vm.ID, u)
	case vmOpStart:
		status := structs.VM_PROVISIONING
		if vm.OnlineAt != nil {
			status = structs.VM_ONLINE
		}
		s.update(ctx, vm.ID, query.VMUpdate{Status: &status, ClearError: true})
	case vmOpStop:
		status := structs.VM_STOPPED
		s.update(ctx, vm.ID, query.VMUpdate{Status: &status, ClearError: true})
	case vmOpResize:
		u := query.VMUpdate{ClearPendingSpec: true, ClearError: true}
		var ps VMSpec
		if json.Unmarshal(vm.PendingSpec, &ps) == nil {
			u.VCPU, u.RAMMB, u.DiskGB = &ps.VCPU, &ps.RAMMB, &ps.DiskGB
		}
		s.update(ctx, vm.ID, u)
	case vmOpDelete:
		s.finishDestroy(ctx, vm)
	case vmOpRedo:
		s.redoCreate(ctx, vm)
	case vmOpAdopt:
		s.completeAdopt(ctx, vm, j)
	case vmOpRelease:
		s.finishRelease(ctx, vm)
	}
}

func (s *VMService) onFailed(ctx context.Context, vm *structs.VM, op string, j socket.HostJobStatus) {
	msg := j.Error
	if j.Step != "" {
		msg = j.Step + ": " + msg
	}
	if len(j.Detail) > 0 && string(j.Detail) != "null" {
		msg += " " + string(j.Detail)
	}
	switch op {
	case vmOpCreate:
		s.fail(ctx, vm, "vm_create failed at "+msg)
	case vmOpDelete:
		if j.Error == socket.VMErrNotFound {
			s.finishDestroy(ctx, vm)
			return
		}
		s.update(ctx, vm.ID, query.VMUpdate{Error: strPtr("vm_delete failed: " + msg)})
	case vmOpRedo:
		if j.Error == socket.VMErrNotFound {
			s.redoCreate(ctx, vm)
			return
		}
		s.fail(ctx, vm, "retry could not remove the old vm: "+msg)
	case vmOpResize:
		s.update(ctx, vm.ID, query.VMUpdate{ClearPendingSpec: true, Error: strPtr("vm_resize failed: " + msg)})
	case vmOpAdopt:
		if vm.Status == structs.VM_PENDING {
			s.failAdopt(ctx, vm, "vm_adopt failed: "+msg)
		}
	case vmOpRelease:
		// No VM with that id any more: nothing carries the marker.
		if j.Error == socket.VMErrNotFound {
			s.finishRelease(ctx, vm)
			return
		}
		s.update(ctx, vm.ID, query.VMUpdate{Error: strPtr("vm_release failed: " + msg)})
	default:
		s.update(ctx, vm.ID, query.VMUpdate{Error: strPtr("vm_" + op + " failed: " + msg)})
	}
}

// WorkerRegistration is what a worker's registration tells the VM service:
// the token its connection authenticated with and its capabilities.
type WorkerRegistration struct {
	TokenID      int
	Capabilities []string
}

// OnWorkerRegistered marks a VM online on its runner's first registration,
// has the host eject the token-bearing seed ISO and rotates the seed token.
// Every registration also completes a rotation waiting for the new token.
func (s *VMService) OnWorkerRegistered(ctx context.Context, workerID int, ip string, reg WorkerRegistration) {
	if s.Rotator != nil {
		s.Rotator.OnAuthenticated(ctx, workerID, reg.TokenID)
	}
	vm, err := query.GetJoiningVMByWorker(db.DB, workerID)
	if err != nil {
		if !errors.Is(err, query.ErrNotFound) {
			logger.WarnCtx(ctx, "vm", "join lookup failed", logger.F{"worker_id": workerID, "error": err})
		}
		return
	}
	now := s.now()
	status, step := structs.VM_ONLINE, "joined"
	u := query.VMUpdate{Status: &status, Step: &step, OnlineAt: &now, ClearError: true}
	if vm.IP == nil && ip != "" {
		u.IP = &ip
	}
	s.update(ctx, vm.ID, u)
	if err := query.SetWorkerServer(db.DB, workerID, vm.ServerID); err != nil {
		logger.WarnCtx(ctx, "vm", "could not bind worker to server", logger.F{"worker_id": workerID, "error": err})
	}
	logger.EventCtx(ctx, logger.LevelInfo, "vm.joined", "vm", "vm runner joined", logger.F{"vm_id": vm.ID, "worker_id": workerID, "server_id": vm.ServerID})
	if err := s.send(ctx, vm.ServerID, socket.MsgVMSeedDetach, socket.VMRef{JobID: newVMJobID(vm.ID, vmOpSeedDetach), LatticeVMID: int64(vm.ID)}); err != nil {
		logger.WarnCtx(ctx, "vm", "could not send vm_seed_detach", logger.F{"vm_id": vm.ID, "error": err})
	}
	if s.Rotator != nil {
		s.Rotator.Start(ctx, vm, workerID, reg.Capabilities)
	}
	s.broadcast(vm.ID)
}

// ---- actions ----

func (s *VMService) guard(ctx context.Context, req VMGuardRequest) error {
	if s.Guard == nil {
		return nil
	}
	if req.Engine == nil {
		req.Engine = db.DB
	}
	return s.Guard(ctx, req)
}

func (s *VMService) command(ctx context.Context, vm *structs.VM, op, msgType string, payload func(job string) any) error {
	if !s.HostHub.IsConnected(vm.ServerID) {
		return vmErr(409, "the server is not connected")
	}
	job := newVMJobID(vm.ID, op)
	if err := query.UpdateVM(db.DB, vm.ID, query.VMUpdate{JobID: &job}); err != nil {
		return err
	}
	if err := s.send(ctx, vm.ServerID, msgType, payload(job)); err != nil {
		return err
	}
	s.step(ctx, vm.ID, query.VMStep{JobID: job, Op: op, Status: "sent"})
	s.broadcast(vm.ID)
	return nil
}

// Start powers a stopped VM on.
func (s *VMService) Start(ctx context.Context, actor VMActor, vm *structs.VM) error {
	if vm.Status != structs.VM_STOPPED {
		return vmErr(409, "only a stopped vm can be started")
	}
	if err := s.guard(ctx, VMGuardRequest{Op: "start", Actor: actor, VM: vm}); err != nil {
		return err
	}
	return s.command(ctx, vm, vmOpStart, socket.MsgVMStart, func(job string) any {
		return socket.VMRef{JobID: job, LatticeVMID: int64(vm.ID)}
	})
}

// Stop shuts a VM down (force: power off).
func (s *VMService) Stop(ctx context.Context, actor VMActor, vm *structs.VM, force bool, timeoutS int) error {
	if vm.Status != structs.VM_ONLINE && vm.Status != structs.VM_PROVISIONING {
		return vmErr(409, "only an online or provisioning vm can be stopped")
	}
	if err := s.guard(ctx, VMGuardRequest{Op: "stop", Actor: actor, VM: vm}); err != nil {
		return err
	}
	return s.command(ctx, vm, vmOpStop, socket.MsgVMStop, func(job string) any {
		return socket.VMStop{JobID: job, LatticeVMID: int64(vm.ID), Force: force, TimeoutS: timeoutS}
	})
}

// ResizeDelta is what a resize adds on top of what the VM already holds
// (shrinks free nothing until applied, so they count as 0).
func ResizeDelta(cur, next VMSpec) VMSpec {
	return VMSpec{VCPU: max(0, next.VCPU-cur.VCPU), RAMMB: max(0, next.RAMMB-cur.RAMMB), DiskGB: max(0, next.DiskGB-cur.DiskGB)}
}

// Resize changes a VM's vCPU, RAM or disk (disks only grow). The growth must
// fit, checked under the server lock.
func (s *VMService) Resize(ctx context.Context, actor VMActor, vm *structs.VM, req VMSpec) (fit *FitResult, err error) {
	if r := AdoptedRefusal(vm, "resize"); r != nil {
		return nil, r
	}
	if vm.Status != structs.VM_ONLINE && vm.Status != structs.VM_STOPPED {
		return nil, vmErr(409, "only an online or stopped vm can be resized")
	}
	if len(vm.PendingSpec) > 0 {
		return nil, vmErr(409, "a resize is already in progress")
	}
	cur := VMSpec{VCPU: vm.VCPU, RAMMB: vm.RAMMB, DiskGB: vm.DiskGB}
	next := cur
	if req.VCPU != 0 {
		next.VCPU = req.VCPU
	}
	if req.RAMMB != 0 {
		next.RAMMB = req.RAMMB
	}
	if req.DiskGB != 0 {
		next.DiskGB = req.DiskGB
	}
	if next == cur {
		return nil, vmErr(400, "nothing to change")
	}
	if msg := ValidateVMSpec(next); msg != "" {
		return nil, vmErr(400, msg)
	}
	if next.DiskGB < cur.DiskGB {
		return nil, vmErr(400, "disks cannot shrink")
	}
	// Scope and ownership first; quota and host share once the fit is known.
	if err := s.guard(ctx, VMGuardRequest{Op: "resize", Actor: actor, VM: vm}); err != nil {
		return nil, err
	}
	if !s.HostHub.IsConnected(vm.ServerID) {
		return nil, vmErr(409, "the server is not connected")
	}
	srv, err := query.GetServerByID(db.DB, vm.ServerID)
	if err != nil {
		return nil, err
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
	if err := query.LockServer(tx, vm.ServerID); err != nil {
		return nil, err
	}
	in, _, err := fitInput(tx, srv)
	if err != nil {
		return nil, err
	}
	delta := ResizeDelta(cur, next)
	f := FitVM(in, delta)
	if f.Fit == FIT_NO_FIT {
		return &f, &VMError{Status: 409, Message: "the resize does not fit on the server", Data: f}
	}
	if err := s.guard(ctx, VMGuardRequest{Op: "resize", Actor: actor, VM: vm, Spec: &next, Add: delta, Server: srv,
		Fit: f.Fit, VCPUBudget: f.VCPUBudget, RAMBudgetMB: in.MemoryTotalMB - in.ReserveMB, Engine: tx}); err != nil {
		return nil, err
	}
	ps, err := json.Marshal(next)
	if err != nil {
		return nil, err
	}
	if err := query.UpdateVM(tx, vm.ID, query.VMUpdate{PendingSpec: ps}); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	committed = true
	payload := func(job string) any {
		p := socket.VMResize{JobID: job, LatticeVMID: int64(vm.ID)}
		if next.VCPU != cur.VCPU {
			p.VCPUs = &next.VCPU
		}
		if next.RAMMB != cur.RAMMB {
			p.RAMMB = &next.RAMMB
		}
		if next.DiskGB != cur.DiskGB {
			p.DiskGB = &next.DiskGB
		}
		return p
	}
	if err := s.command(ctx, vm, vmOpResize, socket.MsgVMResize, payload); err != nil {
		s.update(ctx, vm.ID, query.VMUpdate{ClearPendingSpec: true})
		return nil, err
	}
	return &f, nil
}

// Retry rebuilds a failed VM: the host removes what the failed attempt left
// (its seed carries a revoked token), then provisioning starts over with a
// new token and attempt number.
func (s *VMService) Retry(ctx context.Context, actor VMActor, vm *structs.VM) error {
	// Retry starts with vm_delete: never for a VM Lattice didn't build.
	if r := AdoptedRefusal(vm, "retry"); r != nil {
		return r
	}
	if vm.Status != structs.VM_FAILED {
		return vmErr(409, "only a failed vm can be retried")
	}
	srv, err := query.GetServerByID(db.DB, vm.ServerID)
	if err != nil {
		return err
	}
	if err := s.guard(ctx, VMGuardRequest{Op: "retry", Actor: actor, VM: vm, Server: srv}); err != nil {
		return err
	}
	if !s.HostHub.IsConnected(vm.ServerID) {
		return vmErr(409, "the server is not connected")
	}
	status := structs.VM_PROVISIONING
	now := s.now()
	if err := query.UpdateVM(db.DB, vm.ID, query.VMUpdate{Status: &status, ProvisioningAt: &now, ClearError: true}); err != nil {
		return err
	}
	return s.command(ctx, vm, vmOpRedo, socket.MsgVMDelete, func(job string) any {
		return socket.VMRef{JobID: job, LatticeVMID: int64(vm.ID)}
	})
}

func (s *VMService) redoCreate(ctx context.Context, vm *structs.VM) {
	attempt := vm.Attempt + 1
	s.update(ctx, vm.ID, query.VMUpdate{Attempt: &attempt})
	s.provision(ctx, vm.ID)
}

// Destroy deletes a VM, its disk, its worker record and its UniFi
// reservation. A VM whose worker runs stacks is refused with the stack names.
//
// reason (DELETE ?reason=) is required from API tokens and recorded on the
// VM, in the audit row and in the vm.destroy event.
func (s *VMService) Destroy(ctx context.Context, actor VMActor, vm *structs.VM, reason string) error {
	// destroying is allowed again: a vm_delete the host refused (vm_busy)
	// would otherwise leave the VM stuck.
	if vm.Status == structs.VM_DESTROYED {
		return vmErr(409, "the vm is already destroyed")
	}
	if r := AdoptedRefusal(vm, "destroy"); r != nil {
		return r
	}
	// Scope and ownership before anything about the VM is revealed.
	if err := s.guard(ctx, VMGuardRequest{Op: "destroy", Actor: actor, VM: vm}); err != nil {
		return err
	}
	if vm.WorkerID != nil {
		stacks, err := query.ActiveStacksOnWorker(db.DB, *vm.WorkerID)
		if err != nil {
			return err
		}
		if len(stacks) > 0 {
			return &VMError{Status: 409, Message: "the vm's worker still runs stacks; move or delete them first", Data: map[string]any{"stacks": stacks}}
		}
	}
	if reason != "" {
		if err := query.SetVMDestroyReason(db.DB, vm.ID, reason); err != nil {
			return err
		}
		vm.DestroyReason = &reason
	}
	// Never reached the host: nothing to delete there.
	if vm.JobID == nil && vm.HVID == nil {
		s.finishDestroy(ctx, vm)
		return nil
	}
	if !s.HostHub.IsConnected(vm.ServerID) {
		return vmErr(409, "the server is not connected")
	}
	status := structs.VM_DESTROYING
	if err := query.UpdateVM(db.DB, vm.ID, query.VMUpdate{Status: &status}); err != nil {
		return err
	}
	if vm.WorkerID != nil {
		if err := query.DeactivateWorkerTokens(db.DB, *vm.WorkerID); err != nil {
			return err
		}
	}
	return s.command(ctx, vm, vmOpDelete, socket.MsgVMDelete, func(job string) any {
		return socket.VMRef{JobID: job, LatticeVMID: int64(vm.ID)}
	})
}

func (s *VMService) finishDestroy(ctx context.Context, vm *structs.VM) {
	u := query.VMUpdate{}
	if s.Unifi != nil && vm.UnifiReservation != nil {
		if err := s.Unifi.Release(ctx, vm.MAC); err != nil {
			logger.WarnCtx(ctx, "vm", "unifi release failed; remove the reservation by hand", logger.F{"vm_id": vm.ID, "mac": vm.MAC, "error": err})
		} else {
			u.ClearUnifi = true
		}
	}
	if vm.WorkerID != nil {
		if err := query.DeactivateWorkerTokens(db.DB, *vm.WorkerID); err != nil {
			logger.ErrorCtx(ctx, "vm", "could not revoke destroyed vm's worker tokens", logger.F{"vm_id": vm.ID, "error": err})
		}
		if err := query.DeleteWorker(db.DB, *vm.WorkerID); err != nil {
			logger.ErrorCtx(ctx, "vm", "could not remove destroyed vm's worker", logger.F{"vm_id": vm.ID, "error": err})
		}
	}
	status := structs.VM_DESTROYED
	now := s.now()
	u.Status, u.DestroyedAt, u.ClearDrift = &status, &now, true
	s.update(ctx, vm.ID, u)
	logger.EventCtx(ctx, logger.LevelInfo, "vm.destroy", "vm", "vm destroyed", logger.F{"vm_id": vm.ID, "server_id": vm.ServerID, "reason": derefStr(vm.DestroyReason)})
	s.broadcast(vm.ID)
}

// ---- reconcile ----

// VMDrift compares a VM with what its host reports ("" when they agree).
// observed is nil when the host does not list the VM.
func VMDrift(vm structs.VM, observed *structs.ServerVM) string {
	switch vm.Status {
	case structs.VM_DESTROYED, structs.VM_PENDING:
		return ""
	}
	if observed == nil {
		if vm.HVID == nil {
			return "" // not built yet
		}
		return "missing on host"
	}
	state := strings.ToLower(derefStr(observed.State))
	switch {
	case vm.Status == structs.VM_ONLINE && state != "running":
		return "online in lattice, " + state + " on host"
	case vm.Status == structs.VM_STOPPED && state == "running":
		return "stopped in lattice, running on host"
	case observed.VCPUs != 0 && observed.VCPUs != vm.VCPU && len(vm.PendingSpec) == 0:
		return fmt.Sprintf("vcpu %d in lattice, %d on host", vm.VCPU, observed.VCPUs)
	}
	return ""
}

// VMOrphans are host VMs marked lattice-vm:<id> that no live Lattice VM on
// that server claims.
func VMOrphans(serverID int, vms []structs.VM, observed []structs.ServerVM) []structs.ServerVM {
	live := map[int]bool{}
	for _, v := range vms {
		if v.ServerID == serverID && v.Status != structs.VM_DESTROYED {
			live[v.ID] = true
		}
	}
	var out []structs.ServerVM
	for _, o := range observed {
		if o.LatticeVMID != nil && !live[*o.LatticeVMID] {
			out = append(out, o)
		}
	}
	return out
}

// Tick runs once a minute: join timeouts, drift, orphans, plan cleanup.
func (s *VMService) Tick(ctx context.Context) {
	now := s.now()
	vms, err := query.ListVMs(db.DB, query.ListVMsFilter{})
	if err != nil {
		logger.WarnCtx(ctx, "vm", "reconcile: list vms failed", logger.F{"error": err})
		return
	}
	s.expireAdoptions(ctx, now)
	for i := range vms {
		v := &vms[i]
		if v.Status == structs.VM_PROVISIONING && v.OnlineAt == nil && v.ProvisioningAt != nil && now.Sub(*v.ProvisioningAt) > VMJoinTimeout {
			s.fail(ctx, v, "runner did not register within 10 minutes")
		}
	}
	servers, err := query.ListServers(db.DB)
	if err != nil {
		logger.WarnCtx(ctx, "vm", "reconcile: list servers failed", logger.F{"error": err})
		return
	}
	var anomalies []healthscan.Anomaly
	for _, srv := range servers {
		if !s.HostHub.IsConnected(srv.ID) {
			continue // its observed list is stale
		}
		observed, err := query.ListServerVMs(db.DB, srv.ID)
		if err != nil {
			continue
		}
		byID := map[int]*structs.ServerVM{}
		for i := range observed {
			if observed[i].LatticeVMID != nil {
				byID[*observed[i].LatticeVMID] = &observed[i]
			}
		}
		for _, v := range vms {
			if v.ServerID != srv.ID {
				continue
			}
			d := VMDrift(v, byID[v.ID])
			if d != derefStr(v.Drift) {
				if d == "" {
					s.update(ctx, v.ID, query.VMUpdate{ClearDrift: true})
				} else {
					s.update(ctx, v.ID, query.VMUpdate{Drift: &d})
					logger.EventCtx(ctx, logger.LevelWarn, "vm.drift", "vm", "vm drift", logger.F{"vm_id": v.ID, "server_id": srv.ID, "drift": d})
				}
				s.broadcast(v.ID)
			}
			if d != "" {
				anomalies = append(anomalies, healthscan.Anomaly{ID: fmt.Sprintf("vm_drift:%d", v.ID), Type: "vm_drift",
					Message: fmt.Sprintf("%s on %s: %s", v.Name, srv.Name, d), DetectedAt: now,
					Details: map[string]any{"vm_id": v.ID, "server_id": srv.ID}})
			}
		}
		for _, o := range VMOrphans(srv.ID, vms, observed) {
			anomalies = append(anomalies, healthscan.Anomaly{ID: fmt.Sprintf("vm_orphan:%d:%s", srv.ID, o.HVID), Type: "vm_orphan",
				Message:    fmt.Sprintf("%s on %s is marked lattice-vm:%d but no Lattice VM owns it", o.Name, srv.Name, *o.LatticeVMID),
				DetectedAt: now, Details: map[string]any{"server_id": srv.ID, "hv_id": o.HVID, "lattice_vm_id": *o.LatticeVMID}})
		}
	}
	s.mu.Lock()
	s.anomalies = anomalies
	s.mu.Unlock()
	if _, err := query.PurgeVMPlans(db.DB, now.Add(-24*time.Hour)); err != nil {
		logger.WarnCtx(ctx, "vm", "plan purge failed", logger.F{"error": err})
	}
	if err := query.PurgeVMAgentAttempts(db.DB, now.Add(-AgentAttemptsRetention)); err != nil {
		logger.WarnCtx(ctx, "vm", "agent attempt purge failed", logger.F{"error": err})
	}
}

// Anomalies are the last tick's drift and orphan findings.
func (s *VMService) Anomalies() []healthscan.Anomaly {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]healthscan.Anomaly(nil), s.anomalies...)
}

// Run runs Tick every minute.
func (s *VMService) Run(ctx context.Context) {
	go func() {
		defer logger.Recover("vm", nil)
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.Tick(ctx)
			}
		}
	}()
}
