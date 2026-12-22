package routers

import "github.com/aidenappl/lattice-api/structs"

// coversStack reports whether a deploy spec built from sentIDs names every
// container the stack currently has. Anything less must be sent with
// "targeted": true: lattice-runner treats an untargeted deploy as the whole
// stack and removes every labelled stack container missing from the spec
// (deploy/executor.go cleanupStaleContainers). Sending a subset untargeted
// deleted geo-api and Photon on 2026-12-22 (APL-961, APL-965).
func coversStack(sentIDs []int, stack []structs.Container) bool {
	sent := make(map[int]bool, len(sentIDs))
	for _, id := range sentIDs {
		sent[id] = true
	}
	for _, c := range stack {
		if !sent[c.ID] {
			return false
		}
	}
	return true
}
