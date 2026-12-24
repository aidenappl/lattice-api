package mailer

import (
	"strings"
	"testing"
	"time"

	"github.com/aidenappl/lattice-api/env"
)

const hostile = `<script>alert("x")</script>&<img src=x onerror=1>`

// every builds one of each email, with hostile text in every dynamic value.
func every(v string) map[string]Email {
	at := time.Date(2026, 12, 24, 9, 30, 0, 0, time.UTC)
	return map[string]Email{
		"worker-disconnected":  WorkerDisconnectedEmail(3, v, at),
		"worker-crash":         WorkerCrashedEmail(3, v, v, v, at),
		"container-unhealthy":  ContainerUnhealthyEmail(42, v, at),
		"deployment-triggered": DeploymentTriggeredEmail(9, v, v, v, 4, at),
		"container-recreated":  ContainerRecreatedEmail(5, v, v, v, at),
		"deployment-failed":    DeploymentFailedEmail(9, v, v, at),
		"deployment-success":   DeploymentSucceededEmail(9, v, at),
		"auto-deploy":          AutoDeployEmail(5, v, v, v, v, at),
		"test":                 TestEmail(),
	}
}

func TestEmailData(t *testing.T) {
	for name, e := range every(hostile) {
		t.Run(name, func(t *testing.T) {
			d := e.Data()
			for _, k := range []string{"title", "subject", "preheader", "body", "action_button_url", "action_button_text", "logo_url", "brand_color", "dark_brand_color", "footer_text"} {
				if v, ok := d[k].(string); !ok || v == "" {
					t.Errorf("%s missing", k)
				}
			}
			if d["hide_unsubscribe"] != true {
				t.Error("alert mail must hide unsubscribe")
			}
			if !strings.HasPrefix(d["subject"].(string), "[Lattice] ") {
				t.Errorf("subject %q", d["subject"])
			}
			for _, k := range []string{"action_button_url", "logo_url", "logo_href"} {
				if !strings.HasPrefix(d[k].(string), "https://") {
					t.Errorf("%s not https: %v", k, d[k])
				}
			}
			switch d["status"] {
			case "error", "warning", "info", "success":
			default:
				t.Errorf("status %v", d["status"])
			}
			if facts, ok := d["facts"].([]map[string]any); ok {
				for _, f := range facts {
					if f["label"] == "" || f["value"] == nil {
						t.Errorf("fact %v", f)
					}
				}
			} else if e.Event != "" {
				t.Error("alert without facts")
			}
			// body and section bodies are raw HTML in the template; facts are
			// escaped by it.
			html := d["body"].(string)
			if secs, ok := d["sections"].([]map[string]any); ok {
				for _, s := range secs {
					html += s["body"].(string)
				}
			}
			if strings.Contains(html, "<script") || strings.Contains(html, "<img") {
				t.Errorf("unescaped input: %s", html)
			}
		})
	}
}

func TestEmailEvents(t *testing.T) {
	known := map[string]bool{"image.auto_deploy_requested": true}
	for _, ev := range AllEventTypes {
		known[ev] = true
	}
	for name, e := range every("x") {
		if e.Event == "" && name != "test" || e.Event != "" && !known[e.Event] {
			t.Errorf("%s: event %q", name, e.Event)
		}
	}
}

func TestWebURL(t *testing.T) {
	defer func(u string) { env.WebURL = u }(env.WebURL)
	for in, want := range map[string]string{"https://l.example.com/": "https://l.example.com", "http://l.example.com": "https://lattice.appleby.cloud", "": "https://lattice.appleby.cloud"} {
		env.WebURL = in
		if got := webURL(); got != want {
			t.Errorf("%q: %s", in, got)
		}
	}
}
