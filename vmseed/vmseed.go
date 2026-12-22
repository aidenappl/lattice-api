// Package vmseed renders the NoCloud seed for a Lattice worker VM (APL-930).
//
// The templates are verbatim copies of lattice-host's
// images/ubuntu-2404/cloud-init files (its AGENTS.md "Seed contract"). Every
// {{name}} is replaced by the JSON encoding of its value: JSON is valid YAML,
// so no value can break out of its field. Keep the copies identical to
// lattice-host's; TestTemplatesHavePlaceholders pins the placeholder set.
package vmseed

import (
	"embed"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

//go:embed templates/*
var files embed.FS

var placeholder = regexp.MustCompile(`\{\{([a-z_]+)\}\}`)

// Input is everything the templates need. WorkerToken is a secret: never log
// a rendered user-data.
type Input struct {
	Hostname          string
	SSHAuthorizedKeys []string
	OrchestratorURL   string
	WorkerToken       string
	WorkerName        string
	InstanceID        string
	MAC               string // 00:15:5d:xx:xx:xx; "" omits network-config
}

// Seed is the rendered data.
type Seed struct {
	UserData, MetaData, NetworkConfig string
}

func render(name string, vals map[string]any) (string, error) {
	raw, err := files.ReadFile("templates/" + name)
	if err != nil {
		return "", err
	}
	var missing []string
	out := placeholder.ReplaceAllStringFunc(string(raw), func(m string) string {
		key := placeholder.FindStringSubmatch(m)[1]
		v, ok := vals[key]
		if !ok {
			missing = append(missing, key)
			return m
		}
		b, _ := json.Marshal(v) // strings and []string never fail
		return string(b)
	})
	if len(missing) > 0 {
		return "", fmt.Errorf("%s: no value for %s", name, strings.Join(missing, ", "))
	}
	return out, nil
}

// Render fills the three templates.
func Render(in Input) (Seed, error) {
	if strings.ContainsAny(in.WorkerToken, "\r\n") {
		return Seed{}, fmt.Errorf("worker token must not contain newlines")
	}
	keys := in.SSHAuthorizedKeys
	if keys == nil {
		keys = []string{}
	}
	var s Seed
	var err error
	if s.UserData, err = render("user-data.tmpl", map[string]any{
		"hostname": in.Hostname, "ssh_authorized_keys": keys, "orchestrator_url": in.OrchestratorURL,
		"worker_token": in.WorkerToken, "worker_name": in.WorkerName,
	}); err != nil {
		return s, err
	}
	if s.MetaData, err = render("meta-data.tmpl", map[string]any{"instance_id": in.InstanceID, "hostname": in.Hostname}); err != nil {
		return s, err
	}
	if in.MAC != "" {
		if s.NetworkConfig, err = render("network-config.dhcp", map[string]any{"mac": strings.ToLower(in.MAC)}); err != nil {
			return s, err
		}
	}
	return s, nil
}
