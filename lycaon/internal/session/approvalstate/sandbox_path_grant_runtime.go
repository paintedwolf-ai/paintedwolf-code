package approvalstate

import (
	"path/filepath"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
)

// PathGrantsSource returns active path grants for a chat session and project.
type PathGrantsSource func(session, project string) []pathgrant.Path

// SandboxPathGrantRuntime coordinates pending path reviews, reads live path
// grants from the gate's unified store, and holds one-use control-plane permits.
type SandboxPathGrantRuntime struct {
	guard        sandboxAskGuard
	pathGrantsMu sync.RWMutex
	pathGrants   PathGrantsSource
	pathAccess   pathgrant.Access
	grantStore   hitl.CapabilityGrantStore
}

// SetPathGrantsSource connects this runtime to the gate's unified path grant store.
func (r *SandboxPathGrantRuntime) SetPathGrantsSource(fn PathGrantsSource, access pathgrant.Access) {
	if r == nil {
		return
	}
	r.pathGrantsMu.Lock()
	defer r.pathGrantsMu.Unlock()
	r.pathGrants = fn
	r.pathAccess = access
}

// NewSandboxPathGrantRuntime constructs empty guard state.
func NewSandboxPathGrantRuntime() *SandboxPathGrantRuntime {
	return &SandboxPathGrantRuntime{guard: sandboxAskGuard{
		normalizeKey: pathgrant.Canonical,
	}}
}

// LockPublish serializes checkpoint publication for (rootSessionID, proposedRoot).
func (r *SandboxPathGrantRuntime) LockPublish(rootSessionID, proposedRoot string) func() {
	if r == nil {
		return func() {}
	}
	return r.guard.lockPublish(rootSessionID, proposedRoot)
}

// EnterAsk records an in-flight ask for (rootSessionID, proposedRoot).
func (r *SandboxPathGrantRuntime) EnterAsk(rootSessionID, proposedRoot string) func() {
	if r == nil {
		return func() {}
	}
	return r.guard.enterAsk(rootSessionID, proposedRoot)
}

// ActiveAskDone returns a waitable end channel for an active ask, or nil.
func (r *SandboxPathGrantRuntime) ActiveAskDone(rootSessionID, proposedRoot string) <-chan struct{} {
	if r == nil {
		return nil
	}
	return r.guard.activeAskDone(rootSessionID, proposedRoot)
}

// Begin reserves an invocation before checkpoint creation.
func (r *SandboxPathGrantRuntime) Begin(rootSessionID, proposedRoot, toolCallID string) (SandboxAskBegin, string) {
	if r == nil {
		return SandboxAskMint, ""
	}
	return r.guard.begin(rootSessionID, proposedRoot, toolCallID)
}

// RegisterPending records checkpointID for proposedRoot after a successful mint.
func (r *SandboxPathGrantRuntime) RegisterPending(rootSessionID, proposedRoot, checkpointID string) {
	if r == nil {
		return
	}
	r.guard.registerPending(rootSessionID, proposedRoot, checkpointID)
}

// AbortMint clears a tool_call reservation when RequestCheckpoint fails after Begin=Mint.
func (r *SandboxPathGrantRuntime) AbortMint(rootSessionID, toolCallID string) {
	if r == nil {
		return
	}
	r.guard.abortMint(rootSessionID, toolCallID)
}

// Finish releases the pending review.
func (r *SandboxPathGrantRuntime) Finish(rootSessionID, proposedRoot string) {
	if r == nil {
		return
	}
	r.guard.finish(rootSessionID, proposedRoot)
}

// FinishCheckpoint releases the pending review only when it still matches checkpointID.
func (r *SandboxPathGrantRuntime) FinishCheckpoint(rootSessionID, proposedRoot, checkpointID string) {
	if r == nil {
		return
	}
	r.guard.finishCheckpoint(rootSessionID, proposedRoot, checkpointID)
}

// SessionWriteRoots returns tree writes or protected reads from the unified store.
func (r *SandboxPathGrantRuntime) SessionWriteRoots(rootSessionID, projectID string) []string {
	grants, access := r.sessionPathGrants(rootSessionID, projectID)
	seen := map[string]struct{}{}
	var roots []string
	for _, grant := range grants {
		if grant.Path == "" || grant.Access != access || (access == pathgrant.AccessWrite && !grant.Tree) {
			continue
		}
		p := grant.Path
		if access == pathgrant.AccessRead && grant.Tree && !strings.HasSuffix(p, string(filepath.Separator)) {
			p += string(filepath.Separator)
		}
		if _, exists := seen[p]; exists {
			continue
		}
		seen[p] = struct{}{}
		roots = append(roots, p)
	}
	return roots
}

func (r *SandboxPathGrantRuntime) sessionPathGrants(rootSessionID, projectID string) ([]pathgrant.Path, pathgrant.Access) {
	if r == nil {
		return nil, ""
	}
	r.pathGrantsMu.RLock()
	source := r.pathGrants
	access := r.pathAccess
	r.pathGrantsMu.RUnlock()
	if source == nil {
		return nil, access
	}
	return source(rootSessionID, projectID), access
}

// ReleaseRun clears one run's pending reviews and one-use control-plane grants.
func (r *SandboxPathGrantRuntime) ReleaseRun(rootSessionID string) {
	if r == nil {
		return
	}
	r.guard.releaseRun(rootSessionID)
	r.pathGrantsMu.RLock()
	store := r.grantStore
	r.pathGrantsMu.RUnlock()
	if store != nil {
		store.ReleaseOnceCategory(rootSessionID, hitl.ApprovalGrantCategoryControlPlane)
	}
}

// ForgetSession releases pending review state and session grants when the chat is disposed.
func (r *SandboxPathGrantRuntime) ForgetSession(rootSessionID string) {
	if r == nil {
		return
	}
	r.guard.forgetSession(rootSessionID)
	r.pathGrantsMu.RLock()
	store := r.grantStore
	r.pathGrantsMu.RUnlock()
	if store != nil {
		store.ForgetSession(rootSessionID)
	}
}
