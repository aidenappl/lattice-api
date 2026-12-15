package routers

import (
	"fmt"
	"regexp"
	"strings"
)

// Deploy-time variable interpolation, following Docker Compose.
//
// Container env values, port mappings, volumes and health checks are stored as
// written in the compose file and resolved here, at deploy, against the merged
// stack + global env. Supported forms:
//
//	$VAR, ${VAR}       the value; left unchanged when VAR is not defined
//	${VAR:-default}    default when VAR is unset or empty
//	${VAR-default}     default when VAR is unset
//	${VAR:?message}    fail the deploy when VAR is unset or empty
//	${VAR?message}     fail the deploy when VAR is unset
//	${VAR:+other}      other when VAR is set and non-empty, else empty
//	${VAR+other}       other when VAR is set, else empty
//	$$                 a literal $
//
// Unlike Compose, an undefined plain $VAR / ${VAR} is left as written rather
// than replaced with an empty string, so a value that merely contains a $ is
// never silently emptied. Defaults are literal text: a ${...} nested inside a
// default is not expanded.

// envRefPattern matches $$, ${NAME}, ${NAME<op><word>} and $NAME.
// Groups: 1 braced name, 2 operator, 3 word, 4 bare name.
var envRefPattern = regexp.MustCompile(`\$\$|\$\{([A-Za-z_][A-Za-z0-9_]*)(?:(:?[-?+])([^}]*))?\}|\$([A-Za-z_][A-Za-z0-9_]*)`)

// requiredVarError is a ${VAR?msg} / ${VAR:?msg} whose variable is missing.
type requiredVarError struct {
	name    string
	message string
}

func (e *requiredVarError) Error() string {
	if e.message == "" {
		return fmt.Sprintf("required variable %s is missing a value", e.name)
	}
	return fmt.Sprintf("required variable %s is missing a value: %s", e.name, e.message)
}

// expandEnvRef evaluates one envRefPattern match. groups holds its submatches.
// ok is false when the reference should be left as written.
func expandEnvRef(groups []string, envVars map[string]any) (val any, ok bool, err error) {
	if groups[0] == "$$" {
		return "$", true, nil
	}
	name, op, word := groups[1], groups[2], groups[3]
	if name == "" {
		name = groups[4]
	}
	v, set := envVars[name]
	empty := !set || v == nil || v == ""

	switch op {
	case "":
		if !set {
			return nil, false, nil
		}
		return v, true, nil
	case ":-":
		if empty {
			return word, true, nil
		}
		return v, true, nil
	case "-":
		if !set {
			return word, true, nil
		}
		return v, true, nil
	case ":?":
		if empty {
			return nil, false, &requiredVarError{name, word}
		}
		return v, true, nil
	case "?":
		if !set {
			return nil, false, &requiredVarError{name, word}
		}
		return v, true, nil
	case ":+":
		if empty {
			return "", true, nil
		}
		return word, true, nil
	case "+":
		if !set {
			return "", true, nil
		}
		return word, true, nil
	}
	return nil, false, nil
}

// submatches returns the submatch strings for loc, "" for unmatched groups.
func submatches(s string, loc []int) []string {
	out := make([]string, len(loc)/2)
	for i := range out {
		if loc[2*i] >= 0 {
			out[i] = s[loc[2*i]:loc[2*i+1]]
		}
	}
	return out
}

// resolveEnvRef resolves s when it is exactly one reference, keeping the
// variable's type (a number stays a number). ok is false when s is not a single
// reference or the reference is left as written.
func resolveEnvRef(s string, envVars map[string]any) (any, bool, error) {
	loc := envRefPattern.FindStringSubmatchIndex(s)
	if loc == nil || loc[0] != 0 || loc[1] != len(s) {
		return nil, false, nil
	}
	return expandEnvRef(submatches(s, loc), envVars)
}

// interpolateEnvRefs expands every reference embedded in s, e.g.
// "postgres://u:${DB_PASSWORD}@db/app" or "http://localhost:${PORT:-8000}/healthcheck".
func interpolateEnvRefs(s string, envVars map[string]any) (string, error) {
	locs := envRefPattern.FindAllStringSubmatchIndex(s, -1)
	if locs == nil {
		return s, nil
	}
	var b strings.Builder
	last := 0
	for _, loc := range locs {
		b.WriteString(s[last:loc[0]])
		val, ok, err := expandEnvRef(submatches(s, loc), envVars)
		if err != nil {
			return "", err
		}
		if ok {
			b.WriteString(fmt.Sprint(val))
		} else {
			b.WriteString(s[loc[0]:loc[1]])
		}
		last = loc[1]
	}
	b.WriteString(s[last:])
	return b.String(), nil
}

// resolveVarsInValue resolves references in val and, recursively, in the
// values of maps and elements of slices. Non-string scalars are returned as is.
func resolveVarsInValue(val any, envVars map[string]any) (any, error) {
	switch v := val.(type) {
	case string:
		if resolved, ok, err := resolveEnvRef(v, envVars); err != nil || ok {
			return resolved, err
		}
		return interpolateEnvRefs(v, envVars)
	case map[string]any:
		result := make(map[string]any, len(v))
		for k, value := range v {
			r, err := resolveVarsInValue(value, envVars)
			if err != nil {
				return nil, err
			}
			result[k] = r
		}
		return result, nil
	case []any:
		result := make([]any, len(v))
		for i, value := range v {
			r, err := resolveVarsInValue(value, envVars)
			if err != nil {
				return nil, err
			}
			result[i] = r
		}
		return result, nil
	default:
		return val, nil
	}
}
