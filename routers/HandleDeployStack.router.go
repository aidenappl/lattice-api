package routers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/mailer"
	"github.com/aidenappl/lattice-api/middleware"
	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/responder"
	"github.com/aidenappl/lattice-api/socket"
	"github.com/gorilla/mux"
)

type DeployHandler struct {
	WorkerHub *socket.WorkerHub
	AdminHub  *socket.AdminHub
}

func (h *DeployHandler) HandleDeployStack(w http.ResponseWriter, r *http.Request) {
	stackID, err := strconv.Atoi(mux.Vars(r)["id"])
	if err != nil {
		responder.SendError(w, http.StatusBadRequest, "invalid stack id")
		return
	}

	// Optional body — if container_ids is provided, only deploy those containers.
	// If force is true, all existing stack containers are removed before deploying.
	var body struct {
		ContainerIDs []int `json:"container_ids"`
		Force        bool  `json:"force"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	user, ok := middleware.GetUserFromContext(r.Context())
	if !ok || user == nil {
		responder.SendError(w, http.StatusUnauthorized, "not authenticated")
		return
	}

	stack, err := query.GetStackByID(db.DB, stackID)
	if err != nil {
		responder.NotFound(w)
		return
	}

	res, derr := h.DeployStack(r.Context(), stack, DeployOptions{
		ContainerIDs: body.ContainerIDs,
		Force:        body.Force,
		UserID:       &user.ID,
		Initiator:    fmt.Sprintf("user %d", user.ID),
	})
	if derr != nil {
		derr.respond(w)
		return
	}
	deployment, containers, targeted := res.Deployment, &res.Containers, res.Targeted

	triggeredBy := user.Email
	if user.Name != nil {
		triggeredBy = *user.Name
	}
	mailer.Notify("deployment.triggered", "Deployment Triggered",
		fmt.Sprintf("Stack <strong>%s</strong> deployment triggered by <strong>%s</strong>.\n\nStrategy: %s\nContainers: %d",
			stack.Name, triggeredBy, stack.DeploymentStrategy, len(*containers)))

	deployAuditDetails := stack.Name
	if targeted {
		names := make([]string, 0, len(*containers))
		for _, c := range *containers {
			names = append(names, c.Name)
		}
		deployAuditDetails += fmt.Sprintf(" [%s]", strings.Join(names, ", "))
	}
	logAudit(r, "deploy", "stack", intPtr(stackID), strPtr(deployAuditDetails))
	responder.NewCreated(w, deployment, "deployment created and sent to worker")
}
