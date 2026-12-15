package routers

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Every handler that writes container records must invalidate the name cache
// (APL-671). A new handler that creates, retires or edits containers without
// calling containerRecordsChanged() fails here rather than in production, where
// the symptom is a minute of logs and lifecycle events filed under a dead row.
func TestContainerRecordWritersInvalidateTheNameCache(t *testing.T) {
	writes := regexp.MustCompile(`query\.(CreateContainer|DeleteContainer|DeleteStack|UpdateContainer)\(`)
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if !writes.Match(src) {
			continue
		}
		checked++
		if !strings.Contains(string(src), "containerRecordsChanged()") {
			t.Errorf("%s writes container records but never calls containerRecordsChanged()", f)
		}
	}
	if checked < 8 {
		t.Fatalf("only %d container-writing handlers found; the pattern has drifted", checked)
	}
}
