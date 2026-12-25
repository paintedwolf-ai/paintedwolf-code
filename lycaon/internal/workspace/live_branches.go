package workspace

import (
	"context"
	"path/filepath"
	"sync"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/viewconfine"
	"github.com/lycaon/lycaon/internal/layeredfs/claim"
	"github.com/lycaon/lycaon/internal/layeredfs/consumer"
)

type branchClaimRecord struct {
	claimed *claim.ClaimedView
	state   claim.WorkspaceStateSnapshot
	layered *branchLayeredView
	// reopen rebuilds the view of a materialized branch an earlier process left.
	reopen func(context.Context) (*branchLayeredView, error)
}

// branchClaims is what one manager has claimed, by branch directory.
type branchClaims struct {
	mu     sync.RWMutex
	byRoot map[string]branchClaimRecord
}

func (c *branchClaims) record(branchRoot string, rec branchClaimRecord) {
	c.mu.Lock()
	c.byRoot[filepath.Clean(branchRoot)] = rec
	c.mu.Unlock()
}

func (c *branchClaims) forget(branchRoot string) {
	c.mu.Lock()
	delete(c.byRoot, filepath.Clean(branchRoot))
	c.mu.Unlock()
}

func (c *branchClaims) of(branchRoot string) (branchClaimRecord, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	rec, ok := c.byRoot[filepath.Clean(branchRoot)]
	return rec, ok
}

// offer records a claim for branchRoot when none is known yet.
func (c *branchClaims) offer(branchRoot string, build func() (branchClaimRecord, error)) error {
	clean := filepath.Clean(branchRoot)
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, known := c.byRoot[clean]; known {
		return nil
	}
	rec, err := build()
	if err != nil {
		return err
	}
	c.byRoot[clean] = rec
	return nil
}

// forgetSettled drops the live records of a view another path settled through its adapter.
func (c *branchClaims) forgetSettled(branchRoot string) {
	rec, _ := c.of(branchRoot)
	if rec.layered != nil {
		if rec.layered.engine != nil {
			consumer.UnregisterEngine(rec.layered.engine)
		}
		rec.layered.services.coordinator.ForgetSettledView(rec.layered.viewID)
	}
	c.forget(branchRoot)
}

// viewBoundary lists the listeners of the claimed views, and the boundary of branchRoot's own view when
// it has one.
func (c *branchClaims) viewBoundary(branchRoot string) (ports []uint16, own confine.ViewBoundary, held bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for root, rec := range c.byRoot {
		if rec.claimed == nil || rec.claimed.Prepared == nil {
			continue
		}
		view := viewconfine.Boundary(rec.claimed.Prepared)
		ports = append(ports, view.DeniedLoopbackPorts...)
		if root == branchRoot {
			own, held = view, true
			if len(view.ReopenedPaths) > 0 {
				// A multi-root branch holds its mounts below this directory.
				own.ReopenedPaths = append(own.ReopenedPaths, branchRoot)
			}
		}
	}
	return ports, own, held
}

// branchViews is the views one manager has prepared, by branch directory.
type branchViews struct {
	mu     sync.Mutex
	byRoot map[string]branchViewState
}

func (v *branchViews) record(branchRoot string, st branchViewState) {
	v.mu.Lock()
	v.byRoot[filepath.Clean(branchRoot)] = st
	v.mu.Unlock()
}

// forget drops the record of views a claim settlement already released.
func (v *branchViews) forget(branchRoot string) {
	v.mu.Lock()
	delete(v.byRoot, filepath.Clean(branchRoot))
	v.mu.Unlock()
}

func (v *branchViews) of(branchRoot string) (branchViewState, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	st, ok := v.byRoot[filepath.Clean(branchRoot)]
	return st, ok
}

func (v *branchViews) mountedHolding(dir string) (string, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	for branchRoot, st := range v.byRoot {
		if st.selection.Facts.PreparationKind == adapter.PreparationMounted && viewsHold(st.views, dir) {
			return branchRoot, true
		}
	}
	return "", false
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

// GiveUpBranchRoot ends the lookup of what this manager holds, so a closed engine is not kept in memory.
func (m *Manager) GiveUpBranchRoot() {
	managers.Lock()
	defer managers.Unlock()
	if root := filepath.Clean(m.branchRoot); managers.byBranchRoot[root] == m {
		delete(managers.byBranchRoot, root)
	}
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

// liveClaim is a branch's claim record in whichever manager holds the branch.
func liveClaim(branchRoot string) (branchClaimRecord, bool) {
	for _, m := range liveManagers() {
		if rec, ok := m.claims.of(branchRoot); ok {
			return rec, true
		}
	}
	return branchClaimRecord{}, false
}

// liveViews is a branch's prepared views in whichever manager holds the branch.
func liveViews(branchRoot string) (branchViewState, bool) {
	for _, m := range liveManagers() {
		if st, ok := m.views.of(branchRoot); ok {
			return st, true
		}
	}
	return branchViewState{}, false
}
