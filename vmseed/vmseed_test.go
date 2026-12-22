package vmseed

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestTemplatesHavePlaceholders(t *testing.T) {
	want := map[string][]string{
		"user-data.tmpl":      {"hostname", "orchestrator_url", "ssh_authorized_keys", "worker_name", "worker_token"},
		"meta-data.tmpl":      {"hostname", "instance_id"},
		"network-config.dhcp": {"mac"},
	}
	for f, keys := range want {
		raw, err := files.ReadFile("templates/" + f)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]bool{}
		for _, m := range placeholder.FindAllStringSubmatch(string(raw), -1) {
			got[m[1]] = true
		}
		if len(got) != len(keys) {
			t.Errorf("%s placeholders = %v, want %v", f, got, keys)
		}
		for _, k := range keys {
			if !got[k] {
				t.Errorf("%s lacks {{%s}}", f, k)
			}
		}
	}
}

func TestRender(t *testing.T) {
	s, err := Render(Input{Hostname: "lattice-vm-12", SSHAuthorizedKeys: []string{"ssh-ed25519 AAA a@b"},
		OrchestratorURL: "wss://lattice-api.appleby.cloud/ws/worker", WorkerToken: `tok"en: x`, WorkerName: "lattice-vm-12",
		InstanceID: "lattice-vm-12-1", MAC: "00:15:5D:0A:0B:0C"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`hostname: "lattice-vm-12"`, `ssh_authorized_keys: ["ssh-ed25519 AAA a@b"]`,
		`- "tok\"en: x"`, `- "wss://lattice-api.appleby.cloud/ws/worker"`} {
		if !strings.Contains(s.UserData, want) {
			t.Errorf("user-data lacks %q", want)
		}
	}
	if strings.Contains(s.UserData, "{{") || strings.Contains(s.MetaData, "{{") || strings.Contains(s.NetworkConfig, "{{") {
		t.Error("unfilled placeholder")
	}
	if !strings.Contains(s.MetaData, `instance-id: "lattice-vm-12-1"`) || !strings.Contains(s.NetworkConfig, `macaddress: "00:15:5d:0a:0b:0c"`) {
		t.Errorf("meta/network:\n%s\n%s", s.MetaData, s.NetworkConfig)
	}
	noNet, _ := Render(Input{Hostname: "h", WorkerToken: "t"})
	if noNet.NetworkConfig != "" || !strings.Contains(noNet.UserData, "ssh_authorized_keys: []") {
		t.Errorf("defaults: %q", noNet.NetworkConfig)
	}
	if _, err := Render(Input{WorkerToken: "a\nb"}); err == nil {
		t.Error("newline token accepted")
	}
	_ = json.Valid
}
