package mailer

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aidenappl/lattice-api/env"
)

func TestProvider(t *testing.T) {
	defer func(p string) { env.MailProvider = p }(env.MailProvider)
	for in, want := range map[string]string{"": "smtp", "smtp": "smtp", "courier": "courier", " Both ": "both", "sendgrid": "smtp"} {
		env.MailProvider = in
		if got := Provider(); got != want {
			t.Errorf("MAIL_PROVIDER=%q: %s, want %s", in, got, want)
		}
	}
}

func TestDispatch(t *testing.T) {
	defer func(p string, s func(*SMTPConfig, string, string) error, c func(context.Context, *SMTPConfig, Email) error) {
		env.MailProvider, smtpSend, courierSend = p, s, c
	}(env.MailProvider, smtpSend, courierSend)

	boom := errors.New("boom")
	cfg := &SMTPConfig{Enabled: true, Host: "smtp.example", Recipients: "a@example.org"}
	cases := []struct {
		name, provider        string
		smtpErr, courierErr   error
		wantSMTP, wantCourier bool
		wantErr               error
	}{
		{"smtp only", "smtp", nil, nil, true, false, nil},
		{"courier only", "courier", nil, nil, false, true, nil},
		{"courier error is returned", "courier", nil, boom, false, true, boom},
		{"both: smtp and courier", "both", nil, nil, true, true, nil},
		{"both: a courier failure doesn't fail the send", "both", nil, boom, true, true, nil},
		{"both: smtp's failure is the send's", "both", boom, nil, true, true, boom},
	}
	for _, c := range cases {
		var s, co int
		smtpSend = func(*SMTPConfig, string, string) error { s++; return c.smtpErr }
		courierSend = func(context.Context, *SMTPConfig, Email) error { co++; return c.courierErr }
		env.MailProvider = c.provider
		err := dispatch(context.Background(), cfg, TestEmail())
		if (s > 0) != c.wantSMTP || (co > 0) != c.wantCourier || !errors.Is(err, c.wantErr) || (c.wantErr == nil && err != nil) {
			t.Errorf("%s: smtp %d courier %d err %v", c.name, s, co, err)
		}
	}
	env.MailProvider = "courier"
	if err := dispatch(context.Background(), &SMTPConfig{Enabled: false, Recipients: "a@example.org"}, TestEmail()); err == nil {
		t.Error("disabled alerts sent")
	}
}

// sendCourier against a fake Courier: the request it makes, suppressed is
// final (no retry), and a 503 is retried by the client.
func TestSendCourier(t *testing.T) {
	defer func(k, u, f string) { env.LatticeCourierKey, env.CourierURL, env.CourierFrom = k, u, f }(env.LatticeCourierKey, env.CourierURL, env.CourierFrom)
	var calls atomic.Int32
	var answer func(w http.ResponseWriter, n int32)
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if r.URL.Path != "/v1/send" || r.Header.Get("Authorization") != "Bearer crr_live_test" || r.Header.Get("Idempotency-Key") == "" {
			t.Errorf("request %s %v", r.URL.Path, r.Header)
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		answer(w, n)
	}))
	defer srv.Close()
	env.LatticeCourierKey, env.CourierURL, env.CourierFrom = "crr_live_test", srv.URL, "lattice@appleby.cloud"
	courierOnce, courierClient = sync.Once{}, nil
	defer func() { courierOnce, courierClient = sync.Once{}, nil }()
	cfg := &SMTPConfig{Enabled: true, FromName: "Lattice", Recipients: "a@example.org, b@example.org"}
	ok := func(w http.ResponseWriter, _ int32) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"batch_id":"b","messages":[]}`))
	}

	answer = ok
	if err := sendCourier(context.Background(), cfg, DeploymentFailedEmail(7, "web", "boom", time.Unix(0, 0))); err != nil {
		t.Fatal(err)
	}
	if got["from"] != "lattice@appleby.cloud" || got["template"] != "generic" || got["html"] != nil || got["data"].(map[string]any)["subject"] != "[Lattice] Deployment Failed" || len(got["to"].([]any)) != 2 {
		t.Errorf("body %v", got)
	}

	calls.Store(0)
	answer = func(w http.ResponseWriter, _ int32) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"error":{"code":"suppressed","message":"every recipient is suppressed"}}`))
	}
	if err := sendCourier(context.Background(), cfg, TestEmail()); !errors.Is(err, ErrSuppressed) || calls.Load() != 1 {
		t.Errorf("suppressed: %v after %d calls", err, calls.Load())
	}

	calls.Store(0)
	answer = func(w http.ResponseWriter, n int32) {
		if n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		ok(w, n)
	}
	if err := sendCourier(context.Background(), cfg, TestEmail()); err != nil || calls.Load() != 2 {
		t.Errorf("503 then ok: %v after %d calls", err, calls.Load())
	}

	env.LatticeCourierKey = ""
	if err := sendCourier(context.Background(), cfg, TestEmail()); err == nil {
		t.Error("sent without a key")
	}
}
