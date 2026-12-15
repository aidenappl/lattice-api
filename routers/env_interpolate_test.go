package routers

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/aidenappl/lattice-api/structs"
)

// interpEnv: SET has a value, EMPTY is defined but empty, NULL is defined as
// JSON null, PORT is a number. UNSET is not defined.
func interpEnv() map[string]any {
	return map[string]any{"SET": "v", "EMPTY": "", "NULL": nil, "PORT": float64(8080)}
}

func TestResolveVarsInValueForms(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    any
		wantErr string // substring; "" means no error
	}{
		// plain
		{"plain braced set", "${SET}", "v", ""},
		{"plain bare set", "$SET", "v", ""},
		{"plain empty", "${EMPTY}", "", ""},
		{"plain unset left as written", "${UNSET}", "${UNSET}", ""},
		{"plain bare unset left as written", "$UNSET", "$UNSET", ""},
		{"plain keeps type", "${PORT}", float64(8080), ""},

		// :-  (unset or empty -> default)
		{":- set", "${SET:-d}", "v", ""},
		{":- empty", "${EMPTY:-d}", "d", ""},
		{":- null", "${NULL:-d}", "d", ""},
		{":- unset", "${UNSET:-d}", "d", ""},
		{":- unset empty default", "${UNSET:-}", "", ""},
		{":- keeps type when set", "${PORT:-1}", float64(8080), ""},
		{":- default with spaces and colons", "${UNSET:-a b:c}", "a b:c", ""},

		// -  (unset -> default)
		{"- set", "${SET-d}", "v", ""},
		{"- empty", "${EMPTY-d}", "", ""},
		{"- unset", "${UNSET-d}", "d", ""},

		// :?  (unset or empty -> error)
		{":? set", "${SET:?need it}", "v", ""},
		{":? empty", "${EMPTY:?need it}", nil, "required variable EMPTY is missing a value: need it"},
		{":? unset", "${UNSET:?need it}", nil, "required variable UNSET is missing a value: need it"},
		{":? unset no message", "${UNSET:?}", nil, "required variable UNSET is missing a value"},

		// ?  (unset -> error)
		{"? set", "${SET?need it}", "v", ""},
		{"? empty", "${EMPTY?need it}", "", ""},
		{"? unset", "${UNSET?need it}", nil, "required variable UNSET is missing a value: need it"},

		// :+ and +
		{":+ set", "${SET:+alt}", "alt", ""},
		{":+ empty", "${EMPTY:+alt}", "", ""},
		{":+ unset", "${UNSET:+alt}", "", ""},
		{"+ set", "${SET+alt}", "alt", ""},
		{"+ empty", "${EMPTY+alt}", "alt", ""},
		{"+ unset", "${UNSET+alt}", "", ""},

		// $$
		{"$$ whole", "$$", "$", ""},
		{"$$ before name is literal", "$$SET", "$SET", ""},
		{"$$ before brace is literal", "$${SET}", "${SET}", ""},

		// embedded
		{"embedded plain", "http://h:${PORT}/x", "http://h:8080/x", ""},
		{"embedded bare", "a-$SET-b", "a-v-b", ""},
		{"embedded :- set", "pre-${SET:-d}-post", "pre-v-post", ""},
		{"embedded :- empty", "pre-${EMPTY:-d}-post", "pre-d-post", ""},
		{"embedded :- unset", "pre-${UNSET:-d}-post", "pre-d-post", ""},
		{"embedded - empty", "pre-${EMPTY-d}-post", "pre--post", ""},
		{"embedded - unset", "pre-${UNSET-d}-post", "pre-d-post", ""},
		{"embedded :? unset", "pre-${UNSET:?m}-post", nil, "required variable UNSET"},
		{"embedded ? empty", "pre-${EMPTY?m}-post", "pre--post", ""},
		{"embedded ? unset", "pre-${UNSET?m}-post", nil, "required variable UNSET"},
		{"embedded unset plain kept", "x${UNSET}y", "x${UNSET}y", ""},
		{"embedded $$", "cost $$5 ${SET}", "cost $5 v", ""},
		{"embedded several", "${SET}:${UNSET:-d}:${PORT}", "v:d:8080", ""},
		{"no references", "plain text", "plain text", ""},
		{"dollar digit untouched", "$2a$10$abc", "$2a$10$abc", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveVarsInValue(tt.in, interpEnv())
			if tt.wantErr != "" {
				var rv *requiredVarError
				if err == nil || !errors.As(err, &rv) || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want requiredVarError containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestResolveVarsInValueNested(t *testing.T) {
	in := map[string]any{
		"list":  []any{"${SET}", "${UNSET:-d}", float64(3)},
		"inner": map[string]any{"k": "x-${PORT}"},
		"flag":  true,
	}
	got, err := resolveVarsInValue(in, interpEnv())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"list":  []any{"v", "d", float64(3)},
		"inner": map[string]any{"k": "x-8080"},
		"flag":  true,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v, want %#v", got, want)
	}

	if _, err := resolveVarsInValue([]any{map[string]any{"k": "${UNSET:?m}"}}, interpEnv()); err == nil {
		t.Error("nested required var: want error")
	}
}

func TestComposeReadsVar(t *testing.T) {
	tests := []struct {
		compose string
		want    bool
	}{
		{"image: x:${LATTICE_TAG}", true},
		{"image: x:${LATTICE_TAG:-latest}", true},
		{"image: x:${LATTICE_TAG-latest}", true},
		{"image: x:${LATTICE_TAG:?set it}", true},
		{"image: x:$LATTICE_TAG", true},
		{"image: x:${LATTICE_TAG_OTHER}", false},
		{"image: x:$LATTICE_TAGS", false},
		{"image: x:$${LATTICE_TAG}", false},
		{"image: x:latest", false},
	}
	for _, tt := range tests {
		t.Run(tt.compose, func(t *testing.T) {
			if got := composeReadsVar(tt.compose, "LATTICE_TAG"); got != tt.want {
				t.Errorf("composeReadsVar = %v, want %v", got, tt.want)
			}
		})
	}
}

// A ${VAR:?msg} whose variable is missing fails the build with a 400 that
// names the container, the field and the variable; defaults resolve.
func TestSpecBuilderRequiredAndDefaultVars(t *testing.T) {
	b := &specBuilder{ctx: context.Background(), env: map[string]any{"SET": "v"}}
	spec, specErr := b.build(structs.Container{
		Name:    "api",
		EnvVars: strp(`{"SYNC":"${SNS_ONESIGNAL_SYNC:-}","NOTIFIER":"${NOTIFIER:-onesignal}","S":"${SET:?x}"}`),
	}, "img", "latest")
	if specErr != nil {
		t.Fatalf("build failed: %v", specErr.err)
	}
	want := map[string]any{"SYNC": "", "NOTIFIER": "onesignal", "S": "v"}
	if got := spec["env_vars"]; !reflect.DeepEqual(got, want) {
		t.Errorf("env_vars = %#v, want %#v", got, want)
	}

	_, specErr = b.build(structs.Container{
		Name:    "api",
		EnvVars: strp(`{"DSN":"${DB_DSN:?set DB_DSN on the stack}"}`),
	}, "img", "latest")
	if specErr == nil {
		t.Fatal("missing required var: want error")
	}
	if specErr.httpStatus() != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", specErr.httpStatus())
	}
	for _, s := range []string{"api", "DSN", "DB_DSN", "set DB_DSN on the stack"} {
		if !strings.Contains(specErr.err.Error(), s) {
			t.Errorf("error %q missing %q", specErr.err, s)
		}
	}
}
