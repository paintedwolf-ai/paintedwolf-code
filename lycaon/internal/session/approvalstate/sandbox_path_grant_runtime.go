package approvalstate

import (
	"path/filepath"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/scopedstore"
)

// PathGrantsSource returns active path grants for a chat session and project.
type PathGrantsSource func(session, project string) []pathgrant.Path

type noPathGrant struct{}

func (noPathGrant) grantID() string { return "" }

// SandboxPathGrantRuntime coordinates pending path reviews, reads live path
// grants from the gate's unified store, and holds one-use control-plane permits.
type SandboxPathGrantRuntime struct {
	guard              sandboxAskGuard[noPathGrant]
	pathGrantsMu       sync.RWMutex
	pathGrants         PathGrantsSource
	pathAccess         pathgrant.Access
	controlPlaneMu     sync.Mutex
	controlPlaneAccess scopedstore.LRU[controlPlaneAccessSlot]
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
	return &SandboxPathGrantRuntime{guard: sandboxAskGuard[noPathGrant]{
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

// SessionExactWriteGrants preserves file scope through boundary preparation.
func (r *SandboxPathGrantRuntime) SessionExactWriteGrants(rootSessionID, projectID string) []confine.ProtectedPathGrant {
	grants, access := r.sessionPathGrants(rootSessionID, projectID)
	if access != pathgrant.AccessWrite {
		return nil
	}
	var exact []confine.ProtectedPathGrant
	for _, grant := range grants {
		if grant.Access == access && !grant.Tree && grant.Path != "" {
			file := confine.NewProtectedPathGrant(grant.Path)
			file.Subtree = false
			exact = append(exact, file)
		}
	}
	return exact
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

// ReleaseRun clears one run's pending reviews.
func (r *SandboxPathGrantRuntime) ReleaseRun(rootSessionID string) {
	if r != nil {
		r.guard.releaseRun(rootSessionID)
	}
}

// ForgetSession releases pending review state when the chat is disposed.
func (r *SandboxPathGrantRuntime) ForgetSession(rootSessionID string) {
	if r == nil {
		return
	}
	r.guard.forgetSession(rootSessionID)
}
