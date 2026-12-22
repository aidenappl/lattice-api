package unifi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
)

func TestPickFree(t *testing.T) {
	f, l, err := ParseRange("10.0.5.10-10.0.5.12")
	if err != nil {
		t.Fatal(err)
	}
	a, ok := PickFree(f, l, map[string]bool{"10.0.5.10": true})
	if !ok || a != netip.MustParseAddr("10.0.5.11") {
		t.Errorf("got %v %v", a, ok)
	}
	if _, ok := PickFree(f, l, map[string]bool{"10.0.5.10": true, "10.0.5.11": true, "10.0.5.12": true}); ok {
		t.Error("full range picked")
	}
	for _, bad := range []string{"", "10.0.5.1", "10.0.5.9-10.0.5.1", "::1-::2"} {
		if _, _, err := ParseRange(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestReserveAndRelease(t *testing.T) {
	var posted user
	var forgot []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-KEY") != "k" {
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"meta":{"rc":"error","msg":"api.err.LoginRequired"},"data":[]}`))
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /proxy/network/api/s/default/rest/user":
			_, _ = w.Write([]byte(`{"meta":{"rc":"ok"},"data":[{"_id":"a","mac":"aa:bb:cc:dd:ee:ff","use_fixedip":true,"fixed_ip":"10.0.5.10"}]}`))
		case "POST /proxy/network/api/s/default/rest/user":
			_ = json.NewDecoder(r.Body).Decode(&posted)
			_, _ = w.Write([]byte(`{"meta":{"rc":"ok"},"data":[{"_id":"new1"}]}`))
		case "POST /proxy/network/api/s/default/cmd/stamgr":
			var b struct{ Macs []string }
			_ = json.NewDecoder(r.Body).Decode(&b)
			forgot = b.Macs
			_, _ = w.Write([]byte(`{"meta":{"rc":"ok"},"data":[]}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	c, err := New(srv.URL, "k", "", "10.0.5.10-10.0.5.20", TLSOptions{})
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.Reserve(context.Background(), "00:15:5D:4C:00:01", "lattice-vm-1", []string{"10.0.5.11"})
	if err != nil {
		t.Fatal(err)
	}
	if res.IP != "10.0.5.12" || res.ID != "new1" || posted.MAC != "00:15:5d:4c:00:01" || !posted.UseFixedIP {
		t.Errorf("res=%+v posted=%+v", res, posted)
	}
	if err := c.Release(context.Background(), "00:15:5d:4c:00:01"); err != nil || len(forgot) != 1 {
		t.Errorf("release: %v %v", err, forgot)
	}
	bad, _ := New(srv.URL, "wrong", "", "10.0.5.10-10.0.5.20", TLSOptions{})
	if _, err := bad.Reserve(context.Background(), "00:15:5d:4c:00:01", "x", nil); err == nil {
		t.Error("bad key accepted")
	}
	if c, err := New("", "", "", "", TLSOptions{}); c != nil || err != nil {
		t.Error("unconfigured should be nil, nil")
	}
}
