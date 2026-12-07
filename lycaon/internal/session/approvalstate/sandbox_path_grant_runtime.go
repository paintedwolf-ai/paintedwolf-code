package approvalstate

import (
	"os"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/scopedstore"
)

// pathRunGrantCap bounds the unnamed path grants one chat derives while commands run.
const pathRunGrantCap = 32

// PathGrantsSource returns active path grants for a chat session and project.
type PathGrantsSource func(session, project string) []pathgrant.Path

// SandboxPathGrantRuntime stores one independent read or write grant set.
type SandboxPathGrantRuntime struct {
	guard              sandboxAskGuard[PathChatGrant]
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

// PathChatGrant is one revocable chat path authority.
type PathChatGrant struct {
	ID        string
	Root      string
	CreatedAt time.Time
	// ExpiresAt bounds the grant; nil means the chat's lifetime.
	ExpiresAt          *time.Time
	SourceCheckpointID string
	directoryIdentity  string
}

func (g PathChatGrant) grantID() string           { return g.ID }
func (g PathChatGrant) grantCheckpointID() string { return g.SourceCheckpointID }

// expired reports whether the grant's time bound has passed.
func (g PathChatGrant) expired(now time.Time) bool {
	return g.ExpiresAt != nil && !g.ExpiresAt.After(now)
}

// Live reports whether the grant still carries authority.
func (g PathChatGrant) Live(now time.Time) bool {
	return !g.expired(now) && (g.directoryIdentity == "" || stillCreatedDirectory(g.Root, g.directoryIdentity))
}

func stillCreatedDirectory(path, id string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() {
		return false
	}
	current, err := fspath.EntryIdentity(path)
	return err == nil && id == current
}

// NewSandboxPathGrantRuntime constructs empty guard state.
func NewSandboxPathGrantRuntime() *SandboxPathGrantRuntime {
	return &SandboxPathGrantRuntime{guard: sandboxAskGuard[PathChatGrant]{
		overlayCap:   pathRunGrantCap,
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

// GrantSessionWriteRoot records implicit chat authority.
func (r *SandboxPathGrantRuntime) GrantSessionWriteRoot(rootSessionID, root string) {
	_ = r.grantChat(rootSessionID, root, "", "", "", nil)
}

// GrantChat records a human-approved, revocable chat path lease. A nil
// expiresAt lasts for the chat; a deadline is the rung the person chose.
func (r *SandboxPathGrantRuntime) GrantChat(rootSessionID, root, grantID, checkpointID string, expiresAt *time.Time) bool {
	return r.grantChat(rootSessionID, root, "", strings.TrimSpace(grantID), strings.TrimSpace(checkpointID), expiresAt)
}

// GrantCreatedDirectory binds the lease to the directory created by the approval.
func (r *SandboxPathGrantRuntime) GrantCreatedDirectory(rootSessionID, root, id, grantID, checkpointID string, expiresAt *time.Time) bool {
	if id == "" || !stillCreatedDirectory(root, id) {
		return false
	}
	return r.grantChat(rootSessionID, root, id, strings.TrimSpace(grantID), strings.TrimSpace(checkpointID), expiresAt)
}

// Reinstalling the same live path grant is a no-op; a retired one is replaced.
func (r *SandboxPathGrantRuntime) grantChat(rootSessionID, root, directoryIdentity, grantID, checkpointID string, expiresAt *time.Time) bool {
	if r == nil {
		return false
	}
	key := pathgrant.Canonical(root)
	if key == "" || key == "." {
		return false
	}
	now := time.Now().UTC()
	return r.guard.mergeGrants(rootSessionID, func(existing []PathChatGrant) ([]PathChatGrant, bool) {
		next := make([]PathChatGrant, 0, len(existing)+1)
		for _, grant := range existing {
			if grant.ID == grantID && grant.Root == key {
				if grant.Live(now) {
					return nil, false
				}
				continue
			}
			next = append(next, grant)
		}
		return append(next, PathChatGrant{
			ID: grantID, Root: key, CreatedAt: now, ExpiresAt: expiresAt, SourceCheckpointID: checkpointID,
			directoryIdentity: directoryIdentity,
		}), true
	})
}

// ListChatGrants returns the chat write-root leases for one session tree.
func (r *SandboxPathGrantRuntime) ListChatGrants(rootSessionID string) []PathChatGrant {
	if r == nil {
		return nil
	}
	return r.guard.listGrants(rootSessionID)
}

// ListAllChatGrants returns human-approved write-root leases for every chat.
func (r *SandboxPathGrantRuntime) ListAllChatGrants() map[string][]PathChatGrant {
	if r == nil {
		return nil
	}
	return r.guard.listAllGrants()
}

// FindByID locates a human-approved chat write-root lease.
func (r *SandboxPathGrantRuntime) FindByID(id string) (PathChatGrant, string, bool) {
	if r == nil {
		return PathChatGrant{}, "", false
	}
	return r.guard.findByID(id)
}

// RevokeByID removes every write root installed by one approval option.
func (r *SandboxPathGrantRuntime) RevokeByID(id string) (PathChatGrant, bool) {
	if r == nil {
		return PathChatGrant{}, false
	}
	return r.guard.revokeByID(id, "")
}

// RevokeByIDInstalledBy removes write roots only when their installing checkpoint still identifies them.
func (r *SandboxPathGrantRuntime) RevokeByIDInstalledBy(id, checkpointID string) (PathChatGrant, bool) {
	checkpointID = strings.TrimSpace(checkpointID)
	if r == nil || checkpointID == "" {
		return PathChatGrant{}, false
	}
	return r.guard.revokeByID(id, checkpointID)
}

// SessionWriteRoots is the chat's live authority: approved paths not yet
// created are included, grants past their deadline are not.
func (r *SandboxPathGrantRuntime) SessionWriteRoots(rootSessionID string) []string {
	if r == nil {
		return nil
	}
	seen := map[string]struct{}{}
	var roots []string
	addRoot := func(path string) {
		if path == "" {
			return
		}
		if _, exists := seen[path]; exists {
			return
		}
		seen[path] = struct{}{}
		roots = append(roots, path)
	}
	r.pathGrantsMu.RLock()
	source := r.pathGrants
	access := r.pathAccess
	r.pathGrantsMu.RUnlock()
	if source != nil {
		for _, grant := range source(rootSessionID, "") {
			switch access {
			case pathgrant.AccessWrite:
				if grant.Access == pathgrant.AccessWrite && grant.Tree {
					addRoot(grant.Path)
				}
			case pathgrant.AccessRead:
				if grant.Access == pathgrant.AccessRead && !grant.Tree {
					addRoot(grant.Path)
				}
			}
		}
	}
	now := time.Now()
	r.guard.readGrants(rootSessionID, func(grants []PathChatGrant) {
		for _, grant := range grants {
			if !grant.Live(now) {
				continue
			}
			addRoot(grant.Root)
		}
	})
	return roots
}

// ReleaseRun clears one run's reviews and run grants; approved grants last for the chat.
func (r *SandboxPathGrantRuntime) ReleaseRun(rootSessionID string) {
	if r != nil {
		r.guard.releaseRun(rootSessionID)
	}
}

// ForgetSession releases every grant when the chat is disposed.
func (r *SandboxPathGrantRuntime) ForgetSession(rootSessionID string) {
	if r == nil {
		return
	}
	r.guard.forgetSession(rootSessionID)
}
