package routers

import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/responder"
	"github.com/aidenappl/lattice-api/tools"
	"github.com/gorilla/mux"
)

func HandleCreateContainer(w http.ResponseWriter, r *http.Request) {
	stackID, err := strconv.Atoi(mux.Vars(r)["id"])
	if err != nil {
		responder.SendError(w, http.StatusBadRequest, "invalid stack id")
		return
	}

	var body struct {
		Name          string   `json:"name"`
		Image         string   `json:"image"`
		Tag           string   `json:"tag"`
		PortMappings  *string  `json:"port_mappings"`
		EnvVars       *string  `json:"env_vars"`
		Volumes       *string  `json:"volumes"`
		CPULimit      *float64 `json:"cpu_limit"`
		MemoryLimit   *int     `json:"memory_limit"`
		Replicas      int      `json:"replicas"`
		RestartPolicy *string  `json:"restart_policy"`
		Command       *string  `json:"command"`
		Entrypoint    *string  `json:"entrypoint"`
		HealthCheck   *string  `json:"health_check"`
		Ulimits       *string  `json:"ulimits"`
		RegistryID    *int     `json:"registry_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		responder.BadBody(w, err)
		return
	}
	if body.Name == "" {
		responder.MissingBodyFields(w, "name")
		return
	}
	if err := tools.ValidateName(body.Name); err != nil {
		responder.SendError(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.Image == "" {
		responder.MissingBodyFields(w, "image")
		return
	}
	if body.Tag == "" {
		body.Tag = "latest"
	}
	if body.Replicas <= 0 {
		body.Replicas = 1
	}

	if exists, err := query.ContainerNameExists(db.DB, body.Name, nil); err != nil {
		responder.QueryError(w, err, "failed to check container name")
		return
	} else if exists {
		responder.SendError(w, http.StatusConflict, "a container with that name already exists")
		return
	}

	command, err := commandFromBody("command", body.Command)
	if err != nil {
		responder.SendError(w, http.StatusBadRequest, err.Error())
		return
	}
	entrypoint, err := commandFromBody("entrypoint", body.Entrypoint)
	if err != nil {
		responder.SendError(w, http.StatusBadRequest, err.Error())
		return
	}
	ulimits, err := ulimitsFromBody(body.Ulimits)
	if err != nil {
		responder.SendError(w, http.StatusBadRequest, err.Error())
		return
	}

	container, err := query.CreateContainer(db.DB, query.CreateContainerRequest{
		StackID:       stackID,
		Name:          body.Name,
		Image:         body.Image,
		Tag:           body.Tag,
		PortMappings:  body.PortMappings,
		EnvVars:       body.EnvVars,
		Volumes:       body.Volumes,
		CPULimit:      body.CPULimit,
		MemoryLimit:   body.MemoryLimit,
		Replicas:      body.Replicas,
		RestartPolicy: body.RestartPolicy,
		Command:       command,
		Entrypoint:    entrypoint,
		HealthCheck:   body.HealthCheck,
		Ulimits:       ulimits,
		RegistryID:    body.RegistryID,
	})
	if err != nil {
		responder.QueryError(w, err, "failed to create container")
		return
	}
	containerRecordsChanged()

	logAudit(r, "create", "container", intPtr(container.ID), strPtr(container.Name))
	responder.NewCreated(w, container, "container created")
}
