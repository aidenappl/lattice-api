package routers

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/aidenappl/lattice-api/socket"
	"github.com/aidenappl/lattice-api/structs"
)

// APL-1017: host images, server.image.stale and image_not_found.

func img(name, version string, builtDaysAgo int) structs.ServerImage {
	b := t0.Add(-time.Duration(builtDaysAgo) * 24 * time.Hour)
	return structs.ServerImage{Name: name, Version: version, BuiltAt: &b}
}

func TestImagesFromCapacity(t *testing.T) {
	built := t0.Add(-time.Hour)
	got := ImagesFromCapacity(socket.HostCapacity{Images: []socket.HostImage{
		{Name: "ubuntu-2404", OS: "ubuntu", Version: "2026.12.01", Path: `D:\images\u.vhdx`, SHA256: "ab", SizeBytes: 42, BuiltAt: &built},
		{Name: "debian-12", Version: "1"},
	}})
	if len(got) != 2 || got[0].Name != "ubuntu-2404" || *got[0].OS != "ubuntu" || *got[0].Path != `D:\images\u.vhdx` ||
		*got[0].SHA256 != "ab" || got[0].SizeBytes != 42 || !got[0].BuiltAt.Equal(built) {
		t.Fatalf("converted %+v", got[0])
	}
	if got[1].OS != nil || got[1].Path != nil || got[1].BuiltAt != nil {
		t.Errorf("empty strings become null: %+v", got[1])
	}
}

func TestStaleImages(t *testing.T) {
	in := connected()
	in.Images = []structs.ServerImage{
		img("ubuntu-2404", "old", 90),
		img("ubuntu-2404", "new", 10), // the newest build decides: fresh
		img("debian-12", "v1", 40),    // stale, unused
		img("windows-2025", "v3", 36), // stale, in use
		img("alpine", "edge", 35),     // exactly 35 days: not yet
		{Name: "unknown", Version: "x"},
	}
	in.ImagesInUse = map[string]int{"windows-2025": 2}
	var stale []Condition
	for _, c := range EvaluateServer(in) {
		if c.Event == EvImageStale {
			stale = append(stale, c)
		}
	}
	if len(stale) != 2 {
		t.Fatalf("want debian-12 and windows-2025 stale, got %+v", stale)
	}
	d, w := stale[0], stale[1]
	if d.Fields["image"] != "debian-12" || d.Priority != P3 || d.Fields["age_days"] != 40 || d.Fields["vms_using"] != 0 ||
		d.Fields["server_id"] != 3 {
		t.Errorf("debian-12: %+v", d)
	}
	if w.Fields["image"] != "windows-2025" || w.Fields["version"] != "v3" || w.Fields["vms_using"] != 2 {
		t.Errorf("windows-2025: %+v", w)
	}

	in.Server.MaintenanceUntil = ptr(t0.Add(time.Hour))
	if slices.ContainsFunc(EvaluateServer(in), func(c Condition) bool { return c.Event == EvImageStale }) {
		t.Error("maintenance silences server.image.stale")
	}
}

func TestDueDaily(t *testing.T) {
	stale := func(server int, image string) Condition {
		return cond(EvImageStale, P3, "", map[string]any{"server_id": server, "image": image})
	}
	other := cond(EvDiskLow, P2, "", map[string]any{"server_id": 1})
	last := map[string]time.Time{}
	conds := []Condition{other, stale(1, "a"), stale(1, "b"), stale(2, "a")}

	out, keys := DueDaily(conds, last, t0)
	if len(out) != 4 || len(keys) != 3 {
		t.Fatalf("first tick sends all: %d conds, keys %v", len(out), keys)
	}
	for _, k := range keys {
		last[k] = t0
	}
	out, keys = DueDaily(conds, last, t0.Add(time.Minute))
	if len(out) != 1 || out[0].Event != EvDiskLow || len(keys) != 0 {
		t.Fatalf("within a day only the other event goes: %+v %v", out, keys)
	}
	last["2/a"] = t0.Add(-ImageStaleInterval)
	out, keys = DueDaily(conds, last, t0.Add(time.Minute))
	if len(out) != 2 || !slices.Equal(keys, []string{"2/a"}) {
		t.Fatalf("a day later it goes again: %+v %v", out, keys)
	}
}

func TestImageNotFound(t *testing.T) {
	c := &socket.HostCapacity{Images: []socket.HostImage{{Name: "ubuntu-2404"}, {Name: "debian-12"}, {Name: "ubuntu-2404"}}}
	if imageKnown(c, "windows-2025") || !imageKnown(c, "debian-12") {
		t.Error("imageKnown on a host with images")
	}
	if !imageKnown(&socket.HostCapacity{}, "anything") || !imageKnown(nil, "anything") {
		t.Error("a host that reports no images decides itself")
	}
	if got := availableImages(c); !slices.Equal(got, []string{"debian-12", "ubuntu-2404"}) {
		t.Errorf("availableImages %v", got)
	}

	id := 4
	var err error = ImageNotFound(&id, "windows-2025", availableImages(c))
	var ve *VMError
	if !errors.As(err, &ve) || ve.Status != 400 || ve.Code != 4112 || DenialName(err) != "image_not_found" {
		t.Fatalf("explicit server: %+v", ve)
	}
	data := ve.Data.(map[string]any)
	if *(data["server_id"].(*int)) != 4 || data["image"] != "windows-2025" || !slices.Equal(data["available_images"].([]string), []string{"debian-12", "ubuntu-2404"}) {
		t.Errorf("data %+v", data)
	}
	auto := ImageNotFound(nil, "x", nil)
	ad := auto.Data.(map[string]any)
	if ad["server_id"].(*int) != nil || ad["available_images"] == nil {
		t.Errorf("auto: server_id null and an empty list, got %+v", ad)
	}
	if ErrCodeImageNotAllowed != 4111 {
		t.Error("4111 stays image_not_allowed")
	}
}
