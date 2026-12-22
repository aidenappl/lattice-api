package routers

import (
	"testing"

	"github.com/aidenappl/lattice-api/structs"
)

func TestCoversStack(t *testing.T) {
	stack := []structs.Container{{ID: 1}, {ID: 2}, {ID: 3}}
	tests := []struct {
		name string
		sent []int
		want bool
	}{
		{"every container", []int{1, 2, 3}, true},
		{"every container, extra id", []int{3, 1, 2, 9}, true},
		{"subset", []int{1, 3}, false},
		{"nothing", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := coversStack(tt.sent, stack); got != tt.want {
				t.Fatalf("coversStack(%v) = %v, want %v", tt.sent, got, tt.want)
			}
		})
	}
	if !coversStack(nil, nil) {
		t.Fatal("an empty stack is covered by any spec")
	}
}

// A stalled targeted deployment is re-sent by the monitor from a copy of the
// original payload; the copy must keep "targeted" or the retry deletes the
// rest of the stack (APL-965).
func TestCopyPayloadKeepsTargeted(t *testing.T) {
	orig := map[string]any{"targeted": true, "attempt": 1}
	retry := copyPayload(orig)
	retry["attempt"] = 2
	if retry["targeted"] != true {
		t.Fatalf("retry payload lost targeted: %v", retry)
	}
	if orig["attempt"] != 1 {
		t.Fatal("copyPayload aliased the original")
	}
}
