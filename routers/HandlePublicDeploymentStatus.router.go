package routers

import (
	"net/http"
	"strconv"
	"time"

	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/responder"
	"github.com/gorilla/mux"
)

// PublicDeploymentStatus is what a deploy token may read about one of its
// stack's deployments: enough for CI to wait on it (APL-961).
type PublicDeploymentStatus struct {
	ID          int        `json:"id"`
	StackID     int        `json:"stack_id"`
	Status      string     `json:"status"`
	Strategy    string     `json:"strategy"`
	StartedAt   *time.Time `json:"started_at"`
	CompletedAt *time.Time `json:"completed_at"`
}

// HandlePublicDeploymentStatus answers a deployment's status to the deploy
// token of its stack, so CI can wait for the deploy it started and fail on a
// failed one. Another stack's deployment is 404, like a missing one.
// GET /api/deploy/{token}/deployments/{id}
func HandlePublicDeploymentStatus(w http.ResponseWriter, r *http.Request) {
	dt := deployTokenFrom(w, r)
	if dt == nil {
		return
	}
	id, err := strconv.Atoi(mux.Vars(r)["id"])
	if err != nil || id <= 0 {
		responder.BadBody(w, err)
		return
	}
	d, err := query.GetDeploymentByID(db.DB, id)
	if err != nil || d == nil || d.StackID != dt.StackID {
		responder.NotFound(w)
		return
	}
	responder.New(w, PublicDeploymentStatus{ID: d.ID, StackID: d.StackID, Status: d.Status, Strategy: d.Strategy,
		StartedAt: d.StartedAt, CompletedAt: d.CompletedAt})
}
