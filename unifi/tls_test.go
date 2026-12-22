package unifi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The httptest TLS server's certificate is self-signed, like a UniFi
// gateway's: system roots reject it, a pin or its PEM accepts it.
func tlsServer(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	t.Cleanup(srv.Close)
	sum := sha256.Sum256(srv.Certificate().Raw)
	return srv, hex.EncodeToString(sum[:])
}

func get(t *testing.T, srv *httptest.Server, o TLSOptions) (string, error) {
	t.Helper()
	c, err := New(srv.URL, "k", "", "10.0.5.10-10.0.5.20", o)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	resp, err := c.HTTP.Get(srv.URL)
	if err == nil {
		_ = resp.Body.Close()
	}
	return c.TLSMode, err
}

func TestTLSPinMatch(t *testing.T) {
	srv, fp := tlsServer(t)
	// colons and upper case are accepted
	var b strings.Builder
	for i := 0; i < len(fp); i += 2 {
		if i > 0 {
			b.WriteByte(':')
		}
		b.WriteString(strings.ToUpper(fp[i : i+2]))
	}
	mode, err := get(t, srv, TLSOptions{Fingerprint: b.String()})
	if err != nil || mode != TLSModePin {
		t.Fatalf("pinned self-signed cert: mode %q err %v", mode, err)
	}
}

func TestTLSPinMismatch(t *testing.T) {
	srv, fp := tlsServer(t)
	wrong := "00" + fp[2:]
	if _, err := get(t, srv, TLSOptions{Fingerprint: wrong}); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("a wrong pin must fail the handshake, got %v", err)
	}
}

func TestTLSSystemRootsRejectSelfSigned(t *testing.T) {
	srv, _ := tlsServer(t)
	mode, err := get(t, srv, TLSOptions{})
	if err == nil || mode != TLSModeSystem {
		t.Fatalf("no CA and no pin must not trust a self-signed cert: mode %q err %v", mode, err)
	}
}

func TestTLSCAFile(t *testing.T) {
	srv, fp := tlsServer(t)
	path := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	if mode, err := get(t, srv, TLSOptions{CAFile: path}); err != nil || mode != TLSModeCA {
		t.Fatalf("ca file: mode %q err %v", mode, err)
	}
	if mode, err := get(t, srv, TLSOptions{CAFile: path, Fingerprint: fp}); err != nil || mode != TLSModeCAPin {
		t.Fatalf("ca + pin: mode %q err %v", mode, err)
	}
	if _, err := get(t, srv, TLSOptions{CAFile: path, Fingerprint: "00" + fp[2:]}); err == nil {
		t.Fatal("ca + wrong pin must fail")
	}
}

func TestTLSBadConfig(t *testing.T) {
	for _, o := range []TLSOptions{{Fingerprint: "abc"}, {CAFile: "/nonexistent.pem"}} {
		if c, err := New("https://x", "k", "", "10.0.5.10-10.0.5.20", o); err == nil || c != nil {
			t.Errorf("%+v: want an error", o)
		}
	}
	empty := filepath.Join(t.TempDir(), "empty.pem")
	if err := os.WriteFile(empty, []byte("nope"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := TLSConfig(TLSOptions{CAFile: empty}); err == nil {
		t.Error("a CA file without certificates must fail")
	}
}
