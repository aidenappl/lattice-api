package routers

import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/responder"
	"github.com/aidenappl/lattice-api/structs"
	"github.com/gorilla/mux"
)

func HandleUpdateStack(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(mux.Vars(r)["id"])
	if err != nil {
		responder.SendError(w, http.StatusBadRequest, "invalid stack id")
		return
	}

	var body struct {
		Name                 *string `json:"name"`
		Description          *string `json:"description"`
		WorkerID             *int    `json:"worker_id"`
		Status               *string `json:"status"`
		DeploymentStrategy   *string `json:"deployment_strategy"`
		AutoDeploy           *bool   `json:"auto_deploy"`
		EnvVars              *string `json:"env_vars"`
		SecretEnvKeys        *string `json:"secret_env_keys"`
		PlacementConstraints *string `json:"placement_constraints"`
		ImagePruneKeep       *int    `json:"image_prune_keep"`
		LogLinesPerMinute    *int    `json:"log_lines_per_minute"`
		Active               *bool   `json:"active"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		responder.BadBody(w, err)
		return
	}

	if body.Status != nil {
		validStatuses := map[string]bool{"active": true, "stopped": true, "deploying": true, "deployed": true, "failed": true, "error": true}
		if !validStatuses[*body.Status] {
			responder.SendError(w, http.StatusBadRequest, "invalid status value")
			return
		}
	}
	if body.DeploymentStrategy != nil && !structs.DeploymentStrategy(*body.DeploymentStrategy).IsValid() {
		responder.SendError(w, http.StatusBadRequest, structs.INVALID_DEPLOYMENT_STRATEGY)
		return
	}
	if body.ImagePruneKeep != nil && !structs.ValidImagePruneKeep(*body.ImagePruneKeep) {
		responder.SendError(w, http.StatusBadRequest, structs.INVALID_IMAGE_PRUNE_KEEP)
		return
	}
	if body.LogLinesPerMinute != nil && !structs.ValidLogLinesPerMinute(*body.LogLinesPerMinute) {
		responder.SendError(w, http.StatusBadRequest, structs.INVALID_LOG_LINES_PER_MINUTE)
		return
	}

	var existing *structs.Stack
	if body.EnvVars != nil || body.SecretEnvKeys != nil {
		existing, err = envGetStack(db.DB, id)
		if err != nil {
			responder.NotFound(w)
			return
		}
	}
	// Secret values come back as "***" to anyone who may not read them
	// (canReadSecrets: non-admins, and an admin's API token without
	// secrets:read), and to the web UI until revealed; saving that must keep
	// the stored value, not overwrite it.
	envVars := body.EnvVars
	if envVars != nil {
		merged, err := mergeMaskedEnvVars(existing.EnvVars, *envVars)
		if err != nil {
			responder.SendError(w, http.StatusBadRequest, err.Error())
			return
		}
		envVars = &merged
	}
	var secretKeys *string
	if body.SecretEnvKeys != nil {
		norm, err := normalizeSecretKeys(*body.SecretEnvKeys)
		if err != nil {
			responder.SendError(w, http.StatusBadRequest, err.Error())
			return
		}
		// Whoever may not read secrets may not un-mark one while keeping its
		// value: that would reveal it. Un-marking a key whose value is removed
		// or replaced in the same request reveals nothing.
		if !canReadSecrets(r) {
			final := existing.EnvVars
			if envVars != nil {
				final = envVars
			}
			if len(unmarkReveals(existing.EnvVars, final, parseSecretKeys(existing.SecretEnvKeys), parseSecretKeys(&norm))) > 0 {
				refuseDeclassify(w, r, "stack secret_env_keys")
				return
			}
		}
		secretKeys = &norm
	}

	stack, err := envUpdateStack(db.DB, id, query.UpdateStackRequest{
		Name:                 body.Name,
		Description:          body.Description,
		WorkerID:             body.WorkerID,
		Status:               body.Status,
		DeploymentStrategy:   body.DeploymentStrategy,
		AutoDeploy:           body.AutoDeploy,
		EnvVars:              envVars,
		SecretEnvKeys:        secretKeys,
		PlacementConstraints: body.PlacementConstraints,
		ImagePruneKeep:       body.ImagePruneKeep,
		LogLinesPerMinute:    body.LogLinesPerMinute,
		Active:               body.Active,
	})
	if err != nil {
		responder.QueryError(w, err, "failed to update stack")
		return
	}

	envAudit(r, "update", "stack", intPtr(id), nil)
	responder.New(w, stackForUser(r, stack), "stack updated")
}
