package routers

import (
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Ephemeral volumes (APL-1376): named volumes whose data can be lost
// without harm (go-monitor spools, build caches). A stack whose only
// volumes are ephemeral can move_stateless: the volume is recreated empty on
// the target worker; the old worker keeps its copy until someone prunes it.
//
// A named volume is ephemeral when its top-level compose entry carries the
// label lattice.ephemeral "true"; without the label, when every mount of it
// targets a path of the default rule (DefaultEphemeralTargets, or any path
// ending in /.next/cache). The label "false" opts a volume out of the rule.
// Bind mounts, anonymous volumes outside the rule and external volumes
// always block.

// EphemeralVolumeLabel is the compose volume label that marks a volume.
const EphemeralVolumeLabel = "lattice.ephemeral"

// EphemeralMoveNote is a plan stack's move_note when it moves with
// ephemeral volumes.
const EphemeralMoveNote = "moves (ephemeral volumes recreated empty)"

// DefaultEphemeralTargets are the mount targets treated as ephemeral
// without a label (plus any path ending in /.next/cache).
var DefaultEphemeralTargets = []string{"/var/lib/monitor-spool", "/app/spool"}

// IsDefaultEphemeralTarget reports whether a mount target falls under the
// default rule.
func IsDefaultEphemeralTarget(target string) bool {
	t := strings.TrimSpace(target)
	if !strings.HasPrefix(t, "/") {
		return false
	}
	t = path.Clean(t)
	for _, d := range DefaultEphemeralTargets {
		if t == d {
			return true
		}
	}
	return strings.HasSuffix(t, "/.next/cache")
}

var reVolumeName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

// composeVolume is a top-level volume's settings that matter here.
type composeVolume struct {
	label    string // "", "true", "false" or the invalid value given
	labelSet bool
	external bool
}

// StackVolumes is a stack's volumes as move_stateless sees them.
type StackVolumes struct {
	// Ephemeral names the named volumes that are recreated empty (sorted).
	Ephemeral []string
	// Blockers are the reasons its volumes keep it from moving.
	Blockers []string
	volumes  map[string]composeVolume
}

// MountEphemeral reports whether mounting the named volume source at target
// is ephemeral under this stack's labels (the label wins; without one, the
// default rule decides). Binds and external volumes never are.
func (sv *StackVolumes) MountEphemeral(source, target string) bool {
	if !reVolumeName.MatchString(source) {
		return false
	}
	v := sv.volumes[source]
	switch {
	case v.external:
		return false
	case v.labelSet:
		return v.label == "true"
	}
	return IsDefaultEphemeralTarget(target)
}

func (sv *StackVolumes) addEphemeral(name string) {
	if !containsStr(sv.Ephemeral, name) {
		sv.Ephemeral = append(sv.Ephemeral, name)
		sort.Strings(sv.Ephemeral)
	}
}

func labelValue(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return strings.ToLower(strings.TrimSpace(x))
	default:
		return strings.ToLower(strings.TrimSpace(fmt.Sprint(x)))
	}
}

// volumeLabel reads lattice.ephemeral from a compose labels value (a map or
// a list of key=value).
func volumeLabel(labels any) (string, bool) {
	switch l := labels.(type) {
	case map[string]any:
		if v, ok := l[EphemeralVolumeLabel]; ok {
			return labelValue(v), true
		}
	case []any:
		for _, e := range l {
			s, _ := e.(string)
			k, v, _ := strings.Cut(s, "=")
			if strings.TrimSpace(k) == EphemeralVolumeLabel {
				return labelValue(v), true
			}
		}
	}
	return "", false
}

func parseComposeVolumes(top map[string]any) (map[string]composeVolume, []string) {
	out := map[string]composeVolume{}
	var bad []string
	for name, raw := range top {
		var v composeVolume
		if m, ok := raw.(map[string]any); ok {
			if ext, ok := m["external"]; ok {
				switch e := ext.(type) {
				case bool:
					v.external = e
				case map[string]any:
					v.external = true
				default:
					v.external = labelValue(e) == "true"
				}
			}
			v.label, v.labelSet = volumeLabel(m["labels"])
			if v.labelSet && v.label != "true" && v.label != "false" {
				bad = append(bad, "volume "+name+": "+EphemeralVolumeLabel+" must be \"true\" or \"false\"")
			}
		}
		out[name] = v
	}
	sort.Strings(bad)
	return out, bad
}

// serviceMount is one entry of a service's volumes.
type serviceMount struct {
	kind   string // volume, bind, tmpfs, anonymous, other
	source string
	target string
}

func parseServiceMount(raw any) serviceMount {
	switch m := raw.(type) {
	case string:
		parts := strings.Split(m, ":")
		if len(parts) == 1 {
			return serviceMount{kind: "anonymous", target: parts[0]}
		}
		src := parts[0]
		if reVolumeName.MatchString(src) {
			return serviceMount{kind: "volume", source: src, target: parts[1]}
		}
		return serviceMount{kind: "bind", source: src, target: parts[1]}
	case map[string]any:
		typ, _ := m["type"].(string)
		src, _ := m["source"].(string)
		tgt, _ := m["target"].(string)
		switch typ {
		case "tmpfs":
			return serviceMount{kind: "tmpfs", target: tgt}
		case "volume", "":
			if src == "" {
				return serviceMount{kind: "anonymous", target: tgt}
			}
			if reVolumeName.MatchString(src) {
				return serviceMount{kind: "volume", source: src, target: tgt}
			}
			return serviceMount{kind: "bind", source: src, target: tgt}
		case "bind":
			return serviceMount{kind: "bind", source: src, target: tgt}
		}
		return serviceMount{kind: "other", source: src, target: tgt}
	}
	return serviceMount{kind: "other"}
}

// ClassifyStackVolumes reads a stack's compose: which named volumes are
// ephemeral, and what keeps the stack from moving. A compose that does not
// parse blocks.
func ClassifyStackVolumes(compose *string) *StackVolumes {
	sv := &StackVolumes{volumes: map[string]composeVolume{}}
	if compose == nil || strings.TrimSpace(*compose) == "" {
		return sv
	}
	var doc struct {
		Services map[string]struct {
			Volumes []any `yaml:"volumes"`
		} `yaml:"services"`
		Volumes map[string]any `yaml:"volumes"`
	}
	if err := yaml.Unmarshal([]byte(*compose), &doc); err != nil {
		sv.Blockers = []string{"compose does not parse"}
		return sv
	}
	var bad []string
	sv.volumes, bad = parseComposeVolumes(doc.Volumes)
	sv.Blockers = append(sv.Blockers, bad...)

	names := make([]string, 0, len(doc.Services))
	for n := range doc.Services {
		names = append(names, n)
	}
	sort.Strings(names)
	kept := map[string]bool{} // named volumes that hold data
	ephemeral := map[string]bool{}
	for _, n := range names {
		for _, raw := range doc.Services[n].Volumes {
			m := parseServiceMount(raw)
			switch m.kind {
			case "tmpfs":
				// Memory only: nothing stays behind.
			case "volume":
				if sv.MountEphemeral(m.source, m.target) {
					ephemeral[m.source] = true
				} else {
					kept[m.source] = true
				}
			case "anonymous":
				if !IsDefaultEphemeralTarget(m.target) {
					sv.Blockers = append(sv.Blockers, "service "+n+" mounts an anonymous volume at "+m.target)
				}
			case "bind":
				sv.Blockers = append(sv.Blockers, "service "+n+" bind-mounts "+m.source+" (bind mounts never move)")
			default:
				sv.Blockers = append(sv.Blockers, "service "+n+" mounts volumes it can't classify")
			}
		}
	}
	// A volume mounted once at a kept path holds data everywhere.
	var held []string
	for name := range kept {
		held = append(held, name)
		delete(ephemeral, name)
	}
	if len(held) > 0 {
		sort.Strings(held)
		sv.Blockers = append(sv.Blockers, "named volumes: "+strings.Join(held, ", "))
	}
	for name := range ephemeral {
		sv.addEphemeral(name)
	}
	return sv
}

// RecordMountBlockers classifies a container record's volumes JSON
// ({source: "target[:mode]"}, as compose sync writes it) against the
// stack's compose: ephemeral named mounts pass (and are added to
// Ephemeral), anything else blocks.
func (sv *StackVolumes) RecordMountBlockers(container, volumes string) []string {
	v := strings.TrimSpace(volumes)
	if v == "" || v == "[]" || v == "null" || v == "{}" {
		return nil
	}
	var m map[string]string
	if json.Unmarshal([]byte(v), &m) != nil {
		return []string{"container " + container + " mounts volumes"}
	}
	for src, tgt := range m {
		target, _, _ := strings.Cut(tgt, ":")
		if !sv.MountEphemeral(src, target) {
			return []string{"container " + container + " mounts volumes"}
		}
	}
	for src := range m {
		sv.addEphemeral(src)
	}
	return nil
}

// StackVolumeRowEphemeral reports whether a stack volume row (name and mount
// path) is ephemeral under the stack's compose, adding it when it is.
func (sv *StackVolumes) StackVolumeRowEphemeral(name string, mountPath *string) bool {
	if mountPath == nil || !sv.MountEphemeral(name, *mountPath) {
		return false
	}
	sv.addEphemeral(name)
	return true
}
