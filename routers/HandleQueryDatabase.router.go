package routers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/dbquery"
	"github.com/aidenappl/lattice-api/logger"
	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/responder"
	"github.com/aidenappl/lattice-api/structs"
	"github.com/gorilla/mux"
)

// QueryDatabaseRequest is the body of POST /database-instances/{id}/query.
type QueryDatabaseRequest struct {
	SQL            string `json:"sql"`
	Params         []any  `json:"params"`
	Database       string `json:"database"`
	Limit          int    `json:"limit"`
	TimeoutSeconds int    `json:"timeout_seconds"`
}

// HandleQueryDatabase runs one read-only statement against a managed database
// as its application user, so callers can read the data without the
// credentials ever leaving the control plane. See package dbquery for how
// read-only is enforced. Every query is written to the audit log.
func HandleQueryDatabase(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(mux.Vars(r)["id"])
	if err != nil {
		responder.SendError(w, http.StatusBadRequest, "invalid database instance id")
		return
	}

	var body QueryDatabaseRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256*1024)).Decode(&body); err != nil {
		responder.BadBody(w, err)
		return
	}
	if body.SQL == "" {
		responder.MissingBodyFields(w, "sql")
		return
	}
	if _, err := dbquery.Classify(body.SQL); err != nil {
		responder.SendError(w, http.StatusBadRequest, err.Error())
		return
	}

	instance, err := query.GetDatabaseInstanceByID(db.DB, id)
	if err != nil {
		responder.NotFound(w)
		return
	}
	if instance.Status != string(structs.DBStatusRunning) {
		responder.SendError(w, http.StatusConflict,
			fmt.Sprintf("database is %s; queries need a running instance", instance.Status))
		return
	}
	worker, err := query.GetWorkerByID(db.DB, instance.WorkerID)
	if err != nil {
		responder.QueryError(w, err, "failed to get worker")
		return
	}
	host := worker.Hostname
	if worker.IPAddress != nil && *worker.IPAddress != "" {
		host = *worker.IPAddress
	}

	password := ""
	if instance.Password != nil {
		password = *instance.Password
	}
	database := instance.DatabaseName
	if body.Database != "" {
		database = body.Database
	}

	res, err := dbquery.Run(r.Context(), dbquery.Target{
		Engine:   instance.Engine,
		Host:     host,
		Port:     instance.Port,
		User:     instance.Username,
		Password: password,
		Database: database,
	}, dbquery.Request{
		SQL:     body.SQL,
		Params:  body.Params,
		Limit:   body.Limit,
		Timeout: time.Duration(body.TimeoutSeconds) * time.Second,
	})

	detail := fmt.Sprintf("db=%s sql=%s", database, truncate(body.SQL, 1000))
	fields := logger.F{"instance_id": id, "instance": instance.Name, "database": database, "actor": dbActor(r)}
	if err != nil {
		logAudit(r, "query_failed", "database_instance", intPtr(id), strPtr(detail))
		fields["error"] = err.Error()
		logger.WarnCtx(r.Context(), "database", "read-only query failed", fields)
		responder.SendError(w, http.StatusBadRequest, "query failed: "+err.Error())
		return
	}
	logAudit(r, "query", "database_instance", intPtr(id), strPtr(fmt.Sprintf("%s rows=%d", detail, res.RowCount)))
	fields["rows"] = res.RowCount
	fields["duration_ms"] = res.DurationMS
	logger.InfoCtx(r.Context(), "database", "read-only query", fields)

	responder.New(w, res, "query executed")
}
