package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/aidenappl/lattice-api/middleware"
	"github.com/aidenappl/lattice-api/socket"
	"github.com/aidenappl/lattice-api/structs"
)

// APL-1232: the exec relay over /ws/admin needs containers:exec on an API token with explicit
// scopes, write and admin included; nil-scope tokens and people keep the editor+ role check
// alone, and a viewer stays refused either way.
func TestExecRelayScope(t *testing.T) {
	workerHub := socket.NewWorkerHub()
	worker := &socket.WorkerSession{WorkerID: 5, Send: make(chan []byte, 16)}
	if err := workerHub.Register(worker); err != nil {
		t.Fatal(err)
	}
	ah := socket.NewAdminHandler(socket.NewAdminHub())
	configureAdminHandler(ah, workerHub)

	cases := []struct {
		name      string
		role      string
		token     bool
		scopes    string
		allowed   bool
		scopeMiss bool
	}{
		{"read token", "admin", true, "read", false, true},
		{"write,read,admin token without containers:exec", "admin", true, "write,read,admin", false, true},
		{"admin token", "admin", true, "admin", false, true},
		{"nil-scope token", "admin", true, "", true, false},
		{"write,containers:exec token", "editor", true, "write,containers:exec", true, false},
		{"admin session", "admin", false, "", true, false},
		{"editor session", "editor", false, "", true, false},
		{"viewer session", "viewer", false, "", false, false},
		{"viewer token with containers:exec", "viewer", true, "read,containers:exec", false, false},
		{"viewer nil-scope token", "viewer", true, "", false, false},
	}
	types := []string{socket.MsgExecStart, socket.MsgExecInput, socket.MsgExecResize, socket.MsgExecClose}
	for _, c := range cases {
		s := &socket.AdminSession{ID: "admin-test", Send: make(chan []byte, 16), Role: c.role, APIToken: c.token, Scopes: c.scopes}
		for _, typ := range types {
			ah.OnMessage(s, socket.IncomingMessage{Type: typ, CommandID: "exec-1", Payload: map[string]any{"worker_id": 5.0}})
		}
		forwarded := len(worker.Send)
		for len(worker.Send) > 0 {
			<-worker.Send
		}
		if c.allowed && forwarded != len(types) {
			t.Errorf("%s: %d of %d exec messages reached the worker", c.name, forwarded, len(types))
		}
		if !c.allowed && forwarded != 0 {
			t.Errorf("%s: %d exec messages reached the worker, want none", c.name, forwarded)
		}
		if mayExec(s) != c.allowed {
			t.Errorf("%s: mayExec = %v", c.name, !c.allowed)
		}
		// A start refused for its scope is answered on this session only, for its command id.
		var replies []map[string]any
		for len(s.Send) > 0 {
			var m map[string]any
			_ = json.Unmarshal(<-s.Send, &m)
			replies = append(replies, m)
		}
		if !c.scopeMiss {
			if len(replies) != 0 {
				t.Errorf("%s: unexpected replies %v", c.name, replies)
			}
			continue
		}
		if len(replies) != 1 || replies[0]["type"] != "exec_output" {
			t.Fatalf("%s: replies %v, want one exec_output error", c.name, replies)
		}
		p, _ := replies[0]["payload"].(map[string]any)
		if p["command_id"] != "exec-1" || p["code"] != "scope_missing" || p["needed"] != "containers:exec" || p["error"] == "" {
			t.Errorf("%s: reply payload %v", c.name, p)
		}
	}
}

// The socket records the token's scopes at connect: TokenScopesFunc reads them from the
// request DualAuth authenticated.
func TestAdminSocketRecordsTokenScopes(t *testing.T) {
	ah := socket.NewAdminHandler(socket.NewAdminHub())
	configureAdminHandler(ah, socket.NewWorkerHub())
	ctx := context.WithValue(context.Background(), middleware.UserContextKey, &structs.User{ID: 1, Role: "admin"})
	tok := context.WithValue(ctx, middleware.AuthMethodContextKey, middleware.AuthMethodAPIToken)
	tok = context.WithValue(tok, middleware.APITokenScopesKey, "read")
	if scopes, isToken := ah.TokenScopesFunc(httptest.NewRequest("GET", "/ws/admin", nil).WithContext(tok)); !isToken || scopes != "read" {
		t.Errorf("token: %q %v", scopes, isToken)
	}
	sess := context.WithValue(ctx, middleware.AuthMethodContextKey, middleware.AuthMethodSSO)
	if _, isToken := ah.TokenScopesFunc(httptest.NewRequest("GET", "/ws/admin", nil).WithContext(sess)); isToken {
		t.Error("a session counted as a token")
	}
}
