package workspace

import (
	"context"
	"path/filepath"
	"sync"

	"github.com/lycaon/lycaon/internal/layeredfs/claim"
)

type branchClaimRecord struct {
	claimed *claim.ClaimedView
	state   claim.WorkspaceStateSnapshot
	layered *branchLayeredView
	// reopen rebuilds the view of a materialized branch an earlier process left.
	reopen func(context.Context) (*branchLayeredView, error)
}

// managers finds what is live for a reader that holds only a branch's path. Each branch
// directory has one manager: a newer one starts with nothing live, as a new engine does.
var managers = struct {
	sync.RWMutex
	byBranchRoot map[string]*Manager
}{byBranchRoot: make(map[string]*Manager)}

func (m *Manager) takeBranchRoot() {
	if m.branchRoot == "" {
		return
	}
	managers.Lock()
	managers.byBranchRoot[filepath.Clean(m.branchRoot)] = m
	managers.Unlock()
}

func liveManagers() []*Manager {
	managers.RLock()
	defer managers.RUnlock()
	out := make([]*Manager, 0, len(managers.byBranchRoot))
	for _, m := range managers.byBranchRoot {
		out = append(out, m)
	}
	return out
}

func (m *Manager) recordClaim(branchRoot string, rec branchClaimRecord) {
	m.claimsMu.Lock()
	m.claims[filepath.Clean(branchRoot)] = rec
	m.claimsMu.Unlock()
}

func (m *Manager) forgetClaim(branchRoot string) {
	m.claimsMu.Lock()
	delete(m.claims, filepath.Clean(branchRoot))
	m.claimsMu.Unlock()
}

func (m *Manager) claimOf(branchRoot string) (branchClaimRecord, bool) {
	m.claimsMu.RLock()
	defer m.claimsMu.RUnlock()
	rec, ok := m.claims[filepath.Clean(branchRoot)]
	return rec, ok
}

func (m *Manager) viewsOf(branchRoot string) (branchViewState, bool) {
	m.viewsMu.Lock()
	defer m.viewsMu.Unlock()
	st, ok := m.views[filepath.Clean(branchRoot)]
	return st, ok
}

// liveClaim is a branch's claim record in whichever manager holds the branch.
func liveClaim(branchRoot string) (branchClaimRecord, bool) {
	for _, m := range liveManagers() {
		if rec, ok := m.claimOf(branchRoot); ok {
			return rec, true
		}
	}
	return branchClaimRecord{}, false
}

// liveViews is a branch's prepared views in whichever manager holds the branch.
func liveViews(branchRoot string) (branchViewState, bool) {
	for _, m := range liveManagers() {
		if st, ok := m.viewsOf(branchRoot); ok {
			return st, true
		}
	}
	return branchViewState{}, false
}
