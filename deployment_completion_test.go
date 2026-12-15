package main

import (
	"testing"
	"time"
)

// APL-672: a rolling deploy recreates every container in its spec, but neither
// path that used to set started_at fires for it (no container_status action;
// container_sync never sees the canonical name stop running). Completion is
// therefore what stamps it.
func TestDeploymentCompletionContainerUpdate(t *testing.T) {
	now := time.Date(2026, 12, 15, 2, 21, 40, 0, time.UTC)

	ok := deploymentCompletionContainerUpdate("deployed", now)
	if ok.Status == nil || *ok.Status != "running" {
		t.Fatalf("deployed: status = %v, want running", ok.Status)
	}
	if ok.StartedAt == nil || !ok.StartedAt.Equal(now) {
		t.Fatalf("deployed: started_at = %v, want %v", ok.StartedAt, now)
	}

	failed := deploymentCompletionContainerUpdate("failed", now)
	if failed.Status == nil || *failed.Status != "error" {
		t.Fatalf("failed: status = %v, want error", failed.Status)
	}
	// A failed deploy left (or rolled back to) the previous containers.
	if failed.StartedAt != nil {
		t.Fatalf("failed: started_at = %v, want unchanged (nil)", failed.StartedAt)
	}
}
