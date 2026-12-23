package routers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/responder"
	"github.com/aidenappl/lattice-api/socket"
	"github.com/aidenappl/lattice-api/structs"
)

// DeployOptions is one deploy of a stack's containers.
type DeployOptions struct {
	// ContainerIDs deploys only these containers (targeted); empty = all.
	ContainerIDs []int
	// Force removes every existing stack container before deploying.
	Force bool
	// UserID is recorded as the deployment's triggered_by (nil: none).
	UserID *int
	// Initiator names who started it in the deployment log, e.g. "user 4".
	Initiator string
}

// DeployResult is a deploy handed to the worker.
type DeployResult struct {
	Deployment *structs.Deployment
	Containers []structs.Container
	Targeted   bool
}

// DeployError is a deploy refused or failed before the worker took it.
type DeployError struct {
	Status  int
	Message string
	Err     error
	// Query: answer with responder.QueryError (its status mapping).
	Query bool
	// Dispatch: the worker never got the command (deployment marked failed).
	Dispatch bool
}

func (e *DeployError) Error() string {
	if e.Err != nil {
		return e.Message + ": " + e.Err.Error()
	}
	return e.Message
}

func (e *DeployError) respond(w http.ResponseWriter) {
	switch {
	case e.Query:
		responder.QueryError(w, e.Err, e.Message)
	case e.Dispatch:
		sendDispatchError(w, "deploy", e.Err)
	case e.Err != nil:
		responder.SendError(w, e.Status, e.Message, e.Err)
	default:
		responder.SendError(w, e.Status, e.Message)
	}
}

// DeployStack deploys a stack to its worker: the path POST
// /stacks/{id}/deploy takes, also used by a patch run moving a stateless
// stack (APL-931). It checks the worker and placement, claims the stack,
// records the deployment, sends the deploy command and starts the deployment
// monitor, which then owns the stack's status.
func (h *DeployHandler) DeployStack(ctx context.Context, stack *structs.Stack, opts DeployOptions) (*DeployResult, *DeployError) {
	// Pre-flight validation — must pass before we claim the stack, otherwise
	// a failed check leaves the stack stuck in "deploying" with no deployment.
	if stack.WorkerID == nil {
		return nil, &DeployError{Status: http.StatusBadRequest, Message: "stack has no worker assigned"}
	}

	if !h.WorkerHub.IsConnected(*stack.WorkerID) {
		return nil, &DeployError{Status: http.StatusBadRequest, Message: "worker is not connected"}
	}

	// Validate placement constraints against worker labels
	if stack.PlacementConstraints != nil && *stack.PlacementConstraints != "" {
		worker, wErr := query.GetWorkerByID(db.DB, *stack.WorkerID)
		if wErr == nil && worker != nil {
			var constraints map[string]string
			if json.Unmarshal([]byte(*stack.PlacementConstraints), &constraints) == nil {
				workerLabels := parseWorkerLabels(worker.Labels)
				for key, value := range constraints {
					if workerLabels[key] != value {
						return nil, &DeployError{Status: http.StatusBadRequest,
							Message: fmt.Sprintf("worker does not satisfy placement constraint: %s=%s", key, value)}
					}
				}
			}
		}
	}

	// Atomically claim the stack for deployment — prevents concurrent deploys.
	// All pre-flight checks passed, so it's safe to transition to "deploying".
	claimed, err := query.ClaimStackForDeploy(db.DB, stack.ID)
	if err != nil {
		return nil, &DeployError{Query: true, Message: "failed to claim stack for deploy", Err: err}
	}
	if !claimed {
		return nil, &DeployError{Status: http.StatusConflict, Message: "deployment already in progress for this stack"}
	}

	// The stack is now claimed (status=deploying, deploy_claimed_at=NOW()).
	// Guarantee the claim is released on EVERY post-claim failure path: if we
	// don't successfully hand the deploy off to the worker (or explicitly set a
	// terminal status ourselves), reset the stack to active so a transient DB
	// error can't strand it in "deploying" for the full 30-minute claim window.
	deploySettled := false
	defer func() {
		if !deploySettled {
			releaseStackClaim(ctx, stack.ID)
		}
	}()

	// Fetch containers for this stack
	containers, err := query.ListContainersByStack(db.DB, stack.ID)
	if err != nil {
		return nil, &DeployError{Query: true, Message: "failed to list containers", Err: err}
	}

	// If specific container IDs were requested, filter to only those
	targeted := len(opts.ContainerIDs) > 0
	if targeted && opts.Force {
		// deferred unclaim resets the stack to active
		return nil, &DeployError{Status: http.StatusBadRequest, Message: "force deploy cannot be combined with targeted container deployment"}
	}
	if targeted {
		idSet := make(map[int]bool, len(opts.ContainerIDs))
		for _, cid := range opts.ContainerIDs {
			idSet[cid] = true
		}
		filtered := make([]structs.Container, 0, len(opts.ContainerIDs))
		for _, c := range *containers {
			if idSet[c.ID] {
				filtered = append(filtered, c)
			}
		}
		if len(filtered) == 0 {
			// deferred unclaim resets the stack to active
			return nil, &DeployError{Status: http.StatusBadRequest, Message: "none of the specified container IDs belong to this stack"}
		}
		containers = &filtered
	}

	// Global env vars as the base layer, the stack's own on top (stack wins).
	// A deploy that cannot read either fails rather than shipping without them.
	mergedEnvVars, envErr := loadDeployEnv(stack.EnvVars)
	if envErr != nil {
		return nil, &DeployError{Status: http.StatusInternalServerError, Message: envErr.message, Err: envErr.err}
	}

	// Build container specs with registry auth resolved
	sb := newSpecBuilder(ctx, stack.ID, stack.ComposeYAML, mergedEnvVars, false)
	containerSpecs := make([]map[string]any, 0, len(*containers))
	for _, c := range *containers {
		spec, specErr := sb.build(c, c.Image, c.Tag)
		if specErr != nil {
			return nil, &DeployError{Status: specErr.httpStatus(), Message: specErr.message, Err: specErr.err}
		}
		containerSpecs = append(containerSpecs, spec)
	}

	// Create deployment record and container records in a transaction so
	// partial failures don't leave orphaned state.
	tx, txErr := db.BeginTx()
	if txErr != nil {
		return nil, &DeployError{Status: http.StatusInternalServerError, Message: "failed to start transaction", Err: txErr}
	}
	defer tx.Rollback()

	deployment, err := query.CreateDeployment(tx, query.CreateDeploymentRequest{
		StackID:     stack.ID,
		Strategy:    stack.DeploymentStrategy,
		TriggeredBy: opts.UserID,
	})
	if err != nil {
		return nil, &DeployError{Query: true, Message: "failed to create deployment", Err: err}
	}

	for _, c := range *containers {
		_, err := query.CreateDeploymentContainer(tx, query.CreateDeploymentContainerRequest{
			DeploymentID: deployment.ID,
			ContainerID:  c.ID,
			Image:        c.Image,
			Tag:          c.Tag,
		})
		if err != nil {
			return nil, &DeployError{Query: true, Message: fmt.Sprintf("failed to record deployment container %s", c.Name), Err: err}
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, &DeployError{Status: http.StatusInternalServerError, Message: "failed to commit deployment", Err: err}
	}

	// Log deployment initiation
	writeDeploymentLog(ctx, query.CreateDeploymentLogRequest{
		DeploymentID: deployment.ID,
		Level:        "info",
		Message:      fmt.Sprintf("Deployment initiated by %s for stack '%s' (strategy=%s, containers=%d, targeted=%v, force=%v)", opts.Initiator, stack.Name, stack.DeploymentStrategy, len(*containers), targeted, opts.Force),
	})

	// Send deploy command to worker
	payload := map[string]any{
		"deployment_id": deployment.ID,
		"stack_name":    stack.Name,
		"strategy":      stack.DeploymentStrategy,
		"targeted":      targeted,
		"prune_stale":   !targeted, // whole stack: the runner may remove containers the spec drops (APL-965)
		"force":         opts.Force,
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

	if err := h.WorkerHub.SendJSONToWorker(*stack.WorkerID, socket.NewCommand(ctx, socket.MsgDeploy, payload)); err != nil {
		writeDeploymentLog(ctx, query.CreateDeploymentLogRequest{
			DeploymentID: deployment.ID,
			Level:        "error",
			Message:      fmt.Sprintf("Failed to send deploy command to worker %d: %v", *stack.WorkerID, err),
		})
		failDeployment(ctx, deployment.ID, stack.ID, "dispatch_failed", err)
		// We've set an explicit terminal (failed) status — don't let the deferred
		// unclaim reset it back to active.
		deploySettled = true
		return nil, &DeployError{Dispatch: true, Message: dispatchErrorMessage("deploy", err), Err: err}
	}

	// Deploy command handed off to the worker; the deployment monitor now owns
	// the stack status. Suppress the deferred unclaim.
	deploySettled = true

	writeDeploymentLog(ctx, query.CreateDeploymentLogRequest{
		DeploymentID: deployment.ID,
		Level:        "info",
		Message:      fmt.Sprintf("Deploy command sent to worker %d via WebSocket", *stack.WorkerID),
	})

	h.startDeploymentMonitor(ctx, deployment.ID, stack.ID, *stack.WorkerID, payload)
	return &DeployResult{Deployment: deployment, Containers: *containers, Targeted: targeted}, nil

}
