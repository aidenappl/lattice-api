package routers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/logger"
	"github.com/aidenappl/lattice-api/mailer"
	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/responder"
	"github.com/aidenappl/lattice-api/socket"
	"github.com/aidenappl/lattice-api/structs"
	"github.com/aidenappl/lattice-api/tools"
	"github.com/gorilla/mux"
)

// deployTokenFrom authenticates the {token} path variable: an active deploy
// token, or it answers 401 and returns nil.
func deployTokenFrom(w http.ResponseWriter, r *http.Request) *structs.DeployToken {
	token := mux.Vars(r)["token"]
	if token == "" {
		responder.SendError(w, http.StatusUnauthorized, "missing deploy token")
		return nil
	}
	dt, err := query.GetDeployTokenByHash(db.DB, tools.HashToken(token))
	if err != nil || dt == nil || !dt.Active {
		responder.SendError(w, http.StatusUnauthorized, "invalid deploy token")
		return nil
	}
	return dt
}

// selectContainers narrows a stack's containers to the comma-separated
// names in param, in that order (APL-961: ?containers=geo-api-1,geo-api-2
// rolls those two, one at a time, and leaves the rest alone). An empty param
// keeps them all. A name not in the stack, or one named twice, is an error.
func selectContainers(all []structs.Container, param string) ([]structs.Container, error) {
	if strings.TrimSpace(param) == "" {
		return all, nil
	}
	byName := make(map[string]structs.Container, len(all))
	for _, c := range all {
		byName[c.Name] = c
	}
	var out []structs.Container
	seen := map[string]bool{}
	for _, name := range strings.Split(param, ",") {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		c, ok := byName[name]
		if !ok {
			return nil, fmt.Errorf("container %q is not in this stack", name)
		}
		if seen[name] {
			return nil, fmt.Errorf("container %q is named twice", name)
		}
		seen[name] = true
		out = append(out, c)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("containers names no container")
	}
	return out, nil
}

// targetedDeploy reports whether ?containers= narrowed the deployment to a
// subset. The worker must be told (payload "targeted"): an untargeted deploy
// removes every stack container that isn't in its spec as stale
// (lattice-runner deploy/executor.go cleanupStaleContainers), so a subset sent
// untargeted deletes the rest of the stack. That took geo-api and Photon down
// on 2026-12-22 (APL-961).
func targetedDeploy(param string) bool {
	return strings.TrimSpace(param) != ""
}

// HandlePublicDeploy deploys the token's stack: every container, or the
// ?containers= subset (in that order), as a recorded deployment on the
// stack's strategy; or recreates one ?container= by name (unrecorded).
// POST /api/deploy/{token}
func (h *DeployHandler) HandlePublicDeploy(w http.ResponseWriter, r *http.Request) {
	dt := deployTokenFrom(w, r)
	if dt == nil {
		return
	}

	if err := query.TouchDeployToken(db.DB, dt.ID); err != nil {
		// The deploy proceeds; the token's last-used time is what goes stale.
		logger.WarnCtx(r.Context(), "deploy", "could not record deploy token use", logger.F{"deploy_token_id": dt.ID, "stack_id": dt.StackID, "error": err})
	}

	// Look up the stack
	stack, err := query.GetStackByID(db.DB, dt.StackID)
	if err != nil {
		responder.NotFound(w)
		return
	}

	if stack.WorkerID == nil {
		responder.SendError(w, http.StatusBadRequest, "stack has no worker assigned")
		return
	}

	if !h.WorkerHub.IsConnected(*stack.WorkerID) {
		responder.SendError(w, http.StatusBadRequest, "worker is not connected")
		return
	}

	// APL-677: a stack an operator stopped (stop-all) stays stopped. A CI
	// deploy would otherwise recreate and start it. Start the stack in Lattice
	// to resume token deploys. An unreadable flag (migration 029 not applied)
	// is treated as not stopped, so deploys keep working.
	if stopped, sErr := query.IsStackStopped(db.DB, stack.ID); sErr != nil {
		logger.WarnCtx(r.Context(), "deploy", "could not read stack stop intent; deploying", logger.F{"stack_id": stack.ID, "error": sErr})
	} else if stopped {
		logger.InfoCtx(r.Context(), "deploy", "token deploy refused: stack stopped by an operator", logger.F{"stack_id": stack.ID, "stack": stack.Name, "deploy_token_id": dt.ID})
		responder.SendError(w, http.StatusConflict, fmt.Sprintf("stack %q was stopped in Lattice; start it there to resume deploys", stack.Name))
		return
	}

	// If ?container=name is specified, only recreate that single container
	// instead of doing a full stack deployment.
	if containerName := r.URL.Query().Get("container"); containerName != "" {
		if r.URL.Query().Get("containers") != "" {
			responder.SendError(w, http.StatusBadRequest, "pass container or containers, not both")
			return
		}
		h.handleSingleContainerDeploy(w, r, stack, containerName, dt)
		return
	}

	// Check the ?containers= subset before claiming the stack, so a typo
	// answers 400 and leaves it alone.
	all, err := query.ListContainersByStack(db.DB, stack.ID)
	if err == nil && all == nil {
		err = fmt.Errorf("no container list for stack %d", stack.ID)
	}
	if err != nil {
		responder.QueryError(w, err, "failed to list containers")
		return
	}
	targeted := targetedDeploy(r.URL.Query().Get("containers"))
	selected, selErr := selectContainers(*all, r.URL.Query().Get("containers"))
	if selErr != nil {
		responder.SendError(w, http.StatusBadRequest, selErr.Error())
		return
	}
	containers := &selected

	// Atomically claim the stack for deployment — prevents the check-then-set
	// TOCTOU race where two concurrent token deploys both pass a status check
	// and proceed. A second concurrent deploy/rollback returns 409.
	claimed, err := query.ClaimStackForDeploy(db.DB, stack.ID)
	if err != nil {
		responder.QueryError(w, err, "failed to claim stack for deploy")
		return
	}
	if !claimed {
		responder.SendError(w, http.StatusConflict, "deployment already in progress for this stack")
		return
	}

	// Guarantee the claim is released on every post-claim failure path so a
	// transient error can't strand the stack in "deploying" for 30 minutes.
	deploySettled := false
	defer func() {
		if !deploySettled {
			releaseStackClaim(r.Context(), stack.ID)
		}
	}()

	// Validate placement constraints against worker labels
	if stack.PlacementConstraints != nil && *stack.PlacementConstraints != "" {
		worker, wErr := query.GetWorkerByID(db.DB, *stack.WorkerID)
		if wErr == nil && worker != nil {
			var constraints map[string]string
			if json.Unmarshal([]byte(*stack.PlacementConstraints), &constraints) == nil {
				workerLabels := parseWorkerLabels(worker.Labels)
				for key, value := range constraints {
					if workerLabels[key] != value {
						responder.SendError(w, http.StatusBadRequest,
							fmt.Sprintf("worker does not satisfy placement constraint: %s=%s", key, value))
						return
					}
				}
			}
		}
	}

	// Global env vars as the base layer, the stack's own on top (stack wins).
	// A deploy that cannot read either fails rather than shipping without them.
	mergedEnvVars, envErr := loadDeployEnv(stack.EnvVars)
	if envErr != nil {
		responder.SendError(w, http.StatusInternalServerError, envErr.message, envErr.err)
		return
	}

	// Build container specs with registry auth resolved
	sb := newSpecBuilder(r.Context(), stack.ID, stack.ComposeYAML, mergedEnvVars, false)
	containerSpecs := make([]map[string]any, 0, len(*containers))
	for _, c := range *containers {
		spec, specErr := sb.build(c, c.Image, c.Tag)
		if specErr != nil {
			responder.SendError(w, specErr.httpStatus(), specErr.message, specErr.err)
			return
		}
		containerSpecs = append(containerSpecs, spec)
	}

	// Create deployment record (no user — triggered by CI/CD token)
	deployment, err := query.CreateDeployment(db.DB, query.CreateDeploymentRequest{
		StackID:     stack.ID,
		Strategy:    stack.DeploymentStrategy,
		TriggeredBy: nil,
	})
	if err != nil {
		responder.QueryError(w, err, "failed to create deployment")
		return
	}

	// Record deployment containers
	for _, c := range *containers {
		_, err := query.CreateDeploymentContainer(db.DB, query.CreateDeploymentContainerRequest{
			DeploymentID: deployment.ID,
			ContainerID:  c.ID,
			Image:        c.Image,
			Tag:          c.Tag,
		})
		if err != nil {
			logger.ErrorCtx(r.Context(), "deploy", "failed to record deployment container", logger.F{"container": c.Name, "error": err})
		}
	}

	// Stack is already in "deploying" from ClaimStackForDeploy above.

	// Log deployment initiation
	writeDeploymentLog(r.Context(), query.CreateDeploymentLogRequest{
		DeploymentID: deployment.ID,
		Level:        "info",
		Message:      fmt.Sprintf("Deployment initiated by deploy token %q for stack '%s' (strategy=%s, containers=%d, targeted=%v)", dt.Name, stack.Name, stack.DeploymentStrategy, len(*containers), targeted),
	})

	// Send deploy command to worker
	payload := map[string]any{
		"deployment_id": deployment.ID,
		"stack_name":    stack.Name,
		"strategy":      stack.DeploymentStrategy,
		"targeted":      targeted,
		"prune_stale":   !targeted, // whole stack: the runner may remove containers the spec drops (APL-965)
		"containers":    containerSpecs,
		"attempt":       1,
		"max_retries":   deployMaxRetryCount,
		"image_prune":   structs.ImagePrunePayload(stack.ImagePruneKeep),
	}

	// Include stack-level networks
	if networks, err := query.ListNetworksByStack(db.DB, stack.ID); err == nil && networks != nil && len(*networks) > 0 {
		netSpecs := make([]map[string]any, 0, len(*networks))
		for _, n := range *networks {
			netSpecs = append(netSpecs, map[string]any{
				"name":   n.Name,
				"driver": n.Driver,
			})
		}
		payload["networks"] = netSpecs
	}

	// Include stack-level volumes
	if volumes, err := query.ListVolumesByStack(db.DB, stack.ID); err == nil && volumes != nil && len(*volumes) > 0 {
		volSpecs := make([]map[string]any, 0, len(*volumes))
		for _, v := range *volumes {
			volSpecs = append(volSpecs, map[string]any{
				"name":   v.Name,
				"driver": v.Driver,
			})
		}
		payload["volumes"] = volSpecs
	}

	if err := h.WorkerHub.SendJSONToWorker(*stack.WorkerID, socket.NewCommand(r.Context(), socket.MsgDeploy, payload)); err != nil {
		writeDeploymentLog(r.Context(), query.CreateDeploymentLogRequest{
			DeploymentID: deployment.ID,
			Level:        "error",
			Message:      fmt.Sprintf("Failed to send deploy command to worker %d: %v", *stack.WorkerID, err),
		})
		failDeployment(r.Context(), deployment.ID, stack.ID, "dispatch_failed", err)
		// Explicit terminal status set — suppress the deferred unclaim.
		deploySettled = true
		sendDispatchError(w, "deploy", err)
		return
	}

	// Deploy handed off to the worker; the monitor now owns the stack status.
	deploySettled = true

	writeDeploymentLog(r.Context(), query.CreateDeploymentLogRequest{
		DeploymentID: deployment.ID,
		Level:        "info",
		Message:      fmt.Sprintf("Deploy command sent to worker %d via WebSocket", *stack.WorkerID),
	})

	h.startDeploymentMonitor(r.Context(), deployment.ID, stack.ID, *stack.WorkerID, payload)

	mailer.Notify("deployment.triggered", "Deployment Triggered",
		fmt.Sprintf("Stack <strong>%s</strong> deployment triggered via deploy token <strong>%s</strong>.\n\nStrategy: %s\nContainers: %d",
			stack.Name, dt.Name, stack.DeploymentStrategy, len(*containers)))

	auditDetails := fmt.Sprintf("%s via deploy token %q", stack.Name, dt.Name)
	if commit := r.URL.Query().Get("commit"); commit != "" {
		auditDetails += fmt.Sprintf(" @ %s", commit)
	}
	logAudit(r, "deploy", "stack", intPtr(stack.ID), strPtr(auditDetails))

	responder.NewCreated(w, deployment, "deployment created and sent to worker")
}

// handleSingleContainerDeploy recreates a single container by name within a stack.
// Used when the deploy token URL includes ?container=name.
func (h *DeployHandler) handleSingleContainerDeploy(w http.ResponseWriter, r *http.Request, stack *structs.Stack, containerName string, dt *structs.DeployToken) {
	// Find the container in this stack
	containers, err := query.ListContainersByStack(db.DB, stack.ID)
	if err == nil && containers == nil {
		err = fmt.Errorf("no container list for stack %d", stack.ID)
	}
	if err != nil {
		responder.SendError(w, http.StatusInternalServerError, "failed to list containers", err)
		return
	}

	var target *structs.Container
	for _, c := range *containers {
		if c.Name == containerName {
			target = &c
			break
		}
	}
	if target == nil {
		responder.SendError(w, http.StatusNotFound, fmt.Sprintf("container %q not found in stack %q", containerName, stack.Name))
		return
	}

	// Same payload as HandleRecreateContainer and automations — one builder.
	if err := h.WorkerHub.SendJSONToWorker(*stack.WorkerID, socket.NewCommand(r.Context(), socket.MsgRecreate, recreateContainerPayload(target))); err != nil {
		sendDispatchError(w, "recreate", err)
		return
	}

	logger.InfoCtx(r.Context(), "deploy", "single container deploy triggered via token", logger.F{
		"stack":     stack.Name,
		"container": containerName,
		"token":     dt.Name,
	})

	mailer.Notify("deployment.triggered", "Deployment Triggered",
		fmt.Sprintf("Container <strong>%s</strong> in stack <strong>%s</strong> recreated via deploy token <strong>%s</strong>.",
			containerName, stack.Name, dt.Name))

	containerAuditDetails := fmt.Sprintf("%s/%s via deploy token %q", stack.Name, containerName, dt.Name)
	if commit := r.URL.Query().Get("commit"); commit != "" {
		containerAuditDetails += fmt.Sprintf(" @ %s", commit)
	}
	logAudit(r, "deploy_container", "container", intPtr(target.ID), strPtr(containerAuditDetails))

	responder.New(w, map[string]any{
		"container": containerName,
		"action":    "recreate",
	}, fmt.Sprintf("recreate command sent to %s", containerName))
}
