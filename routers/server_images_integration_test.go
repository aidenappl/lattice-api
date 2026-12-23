//go:build integration

package routers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/aidenappl/lattice-api/db"
	"github.com/aidenappl/lattice-api/query"
	"github.com/aidenappl/lattice-api/socket"
	"github.com/gorilla/mux"
)

// APL-1017: host_capacity images are stored, replaced on the next report and
// returned by GET /admin/servers and /admin/servers/{id}.
func TestServerImagesIngestAndDetail(t *testing.T) {
	conn := guardDB(t)
	srvID, err := query.CreateServer(conn, query.CreateServerRequest{Name: "waterfall", Hostname: "WATERFALL"})
	if err != nil {
		t.Fatal(err)
	}
	h := &ServerHandler{HostHub: socket.NewHostHub(), AdminHub: socket.NewAdminHub(), Live: NewServerLiveSamples()}
	capacity := func(images []socket.HostImage) {
		t.Helper()
		b, err := json.Marshal(map[string]any{"type": socket.MsgHostCapacity, "payload": socket.HostCapacity{Images: images}})
		if err != nil {
			t.Fatal(err)
		}
		if err := h.HandleHostMessage(context.Background(), srvID, socket.IncomingMessage{Type: socket.MsgHostCapacity, Raw: b}); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	fresh := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	capacity([]socket.HostImage{
		{Name: "ubuntu-2404", OS: "ubuntu", Version: "2026.10.01", SHA256: "aa", SizeBytes: 10, BuiltAt: &old},
		{Name: "ubuntu-2404", OS: "ubuntu", Version: "2026.12.20", SHA256: "bb", SizeBytes: 11, BuiltAt: &fresh},
		{Name: "debian-12", Version: "1"},
		{Name: "debian-12", Version: "1"}, // duplicate: kept once
	})
	imgs, err := query.ListServerImages(db.DB, srvID)
	if err != nil || len(imgs) != 3 || imgs[0].Name != "debian-12" || imgs[1].Version != "2026.12.20" || *imgs[1].SHA256 != "bb" {
		t.Fatalf("stored %+v (%v)", imgs, err)
	}

	get := func(target string, vars map[string]string, handler http.HandlerFunc) map[string]any {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, target, nil)
		if vars != nil {
			r = mux.SetURLVars(r, vars)
		}
		w := httptest.NewRecorder()
		handler(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", target, w.Code, w.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body
	}
	detail := get("/admin/servers/x", map[string]string{"id": strconv.Itoa(srvID)}, h.HandleGetServer)["data"].(map[string]any)
	images := detail["images"].([]any)
	if len(images) != 3 || images[1].(map[string]any)["version"] != "2026.12.20" {
		t.Fatalf("detail images %v", images)
	}
	if names := detail["server"].(map[string]any)["image_names"].([]any); len(names) != 2 || names[0] != "debian-12" || names[1] != "ubuntu-2404" {
		t.Errorf("detail image_names %v", names)
	}
	list := get("/admin/servers", nil, h.HandleListServers)["data"].([]any)
	if names := list[0].(map[string]any)["image_names"].([]any); len(names) != 2 {
		t.Errorf("list image_names %v", names)
	}

	// The next report replaces the set; an empty one clears it.
	capacity([]socket.HostImage{{Name: "windows-2025", Version: "3"}})
	if imgs, _ := query.ListServerImages(db.DB, srvID); len(imgs) != 1 || imgs[0].Name != "windows-2025" {
		t.Fatalf("replaced %+v", imgs)
	}
	capacity(nil)
	if imgs, _ := query.ListServerImages(db.DB, srvID); len(imgs) != 0 {
		t.Fatalf("cleared %+v", imgs)
	}
	if list := get("/admin/servers", nil, h.HandleListServers)["data"].([]any); len(list[0].(map[string]any)["image_names"].([]any)) != 0 {
		t.Error("image_names is an empty list, not null")
	}

	// Lattice VMs per image for the stale condition's vms_using.
	if _, err := conn.Exec(`INSERT INTO vms (server_id, name, image, vcpu, ram_mb, disk_gb, mac, status, plan_id)
		VALUES (?, 'a', 'windows-2025', 2, 4096, 40, '00:15:5d:00:00:01', 'online', 'p1'),
		       (?, 'b', 'windows-2025', 2, 4096, 40, '00:15:5d:00:00:02', 'destroyed', 'p2')`, srvID, srvID); err != nil {
		t.Fatal(err)
	}
	if used, err := query.ImagesInUse(db.DB, srvID); err != nil || used["windows-2025"] != 1 {
		t.Fatalf("in use %v %v", used, err)
	}
}
