package socket

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// AuthTokenFunc's token id reaches the session, so a seed-token rotation can
// tell which token a reconnect used (APL-930).
func TestAuthTokenFuncSetsSessionTokenID(t *testing.T) {
	h := NewWorkerHandler(nil)
	h.AuthFunc = func(*http.Request) (int, bool) { return 7, true }
	h.AuthTokenFunc = func(r *http.Request) (int, int, bool) {
		return 7, 42, r.URL.Query().Get("token") == "new"
	}
	got := make(chan int, 1)
	h.OnConnect = func(s *WorkerSession) { got <- s.TokenID }
	srv := httptest.NewServer(h)
	defer srv.Close()
	url := "ws" + strings.TrimPrefix(srv.URL, "http")
	if _, resp, err := websocket.DefaultDialer.Dial(url+"?token=old", nil); err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("AuthTokenFunc decides, not AuthFunc: %v", err)
	}
	conn, _, err := websocket.DefaultDialer.Dial(url+"?token=new", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	select {
	case id := <-got:
		if id != 42 {
			t.Errorf("session TokenID %d, want 42", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no connect")
	}
}
