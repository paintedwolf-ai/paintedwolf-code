package approvalstate

import (
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/hitl"
)

// PortDirection selects which direction a SandboxPortGrantRuntime view projects.
type PortDirection int

const (
	PortDirectionListen PortDirection = iota + 1
	PortDirectionConnect
)

// PortGrantsSource returns active local-port grants for a chat session and project.
type PortGrantsSource func(session, project string) []hitl.LocalPort

// SandboxPortGrantRuntime coordinates pending port reviews and projects live
// local-port grants from the gate's unified store for one direction.
type SandboxPortGrantRuntime struct {
	guard        sandboxAskGuard
	portGrantsMu sync.RWMutex
	portGrants   PortGrantsSource
	direction    PortDirection
}

// SetPortGrantsSource connects this runtime view to the gate's unified port grant store.
func (r *SandboxPortGrantRuntime) SetPortGrantsSource(fn PortGrantsSource, direction PortDirection) {
	if r == nil {
		return
	}
	r.portGrantsMu.Lock()
	defer r.portGrantsMu.Unlock()
	r.portGrants = fn
	r.direction = direction
}

// PortGrantKey canonicalizes a port set for guard and coalesce state:
// "any" for an unnarrowed grant, else the sorted port list.
func PortGrantKey(ports []uint16) string {
	if len(ports) == 0 {
		return "any"
	}
	cp := append([]uint16(nil), ports...)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	parts := make([]string, 0, len(cp))
	for _, p := range cp {
		parts = append(parts, strconv.Itoa(int(p)))
	}
	return strings.Join(parts, ",")
}

// NewSandboxPortGrantRuntime constructs empty guard state.
func NewSandboxPortGrantRuntime() *SandboxPortGrantRuntime {
	return &SandboxPortGrantRuntime{}
}

// Begin reserves an invocation before checkpoint creation.
func (r *SandboxPortGrantRuntime) Begin(rootSessionID, portKey, toolCallID string) (SandboxAskBegin, string) {
	if r == nil {
		return SandboxAskMint, ""
	}
	return r.guard.begin(rootSessionID, portKey, toolCallID)
}

// LockPublish serializes checkpoint publication for (rootSessionID, portKey).
func (r *SandboxPortGrantRuntime) LockPublish(rootSessionID, portKey string) func() {
	if r == nil {
		return func() {}
	}
	return r.guard.lockPublish(rootSessionID, portKey)
}

// EnterAsk records an in-flight ask for (rootSessionID, portKey).
func (r *SandboxPortGrantRuntime) EnterAsk(rootSessionID, portKey string) func() {
	if r == nil {
		return func() {}
	}
	return r.guard.enterAsk(rootSessionID, portKey)
}

// ActiveAskDone returns a waitable end channel for an active ask, or nil.
func (r *SandboxPortGrantRuntime) ActiveAskDone(rootSessionID, portKey string) <-chan struct{} {
	if r == nil {
		return nil
	}
	return r.guard.activeAskDone(rootSessionID, portKey)
}

// RegisterPending publishes the checkpoint for a reserved capability.
func (r *SandboxPortGrantRuntime) RegisterPending(rootSessionID, portKey, checkpointID string) {
	if r == nil {
		return
	}
	r.guard.registerPending(rootSessionID, portKey, checkpointID)
}

// AbortMint clears a tool_call reservation when RequestCheckpoint fails.
func (r *SandboxPortGrantRuntime) AbortMint(rootSessionID, toolCallID string) {
	if r == nil {
		return
	}
	r.guard.abortMint(rootSessionID, toolCallID)
}

// Finish releases the pending review.
func (r *SandboxPortGrantRuntime) Finish(rootSessionID, portKey string) {
	if r == nil {
		return
	}
	r.guard.finish(rootSessionID, portKey)
}

// FinishCheckpoint releases the pending review only when it still matches checkpointID.
func (r *SandboxPortGrantRuntime) FinishCheckpoint(rootSessionID, portKey, checkpointID string) {
	if r == nil {
		return
	}
	r.guard.finishCheckpoint(rootSessionID, portKey, checkpointID)
}

// SessionPorts returns live authority; granted with empty ports covers every port.
func (r *SandboxPortGrantRuntime) SessionPorts(rootSessionID string) (bool, []uint16) {
	return r.SessionPortsForProject(rootSessionID, "")
}

// SessionPortsForProject returns live authority for rootSessionID and projectID;
// granted with empty ports covers every port.
func (r *SandboxPortGrantRuntime) SessionPortsForProject(rootSessionID, projectID string) (bool, []uint16) {
	if r == nil {
		return false, nil
	}
	r.portGrantsMu.RLock()
	source := r.portGrants
	direction := r.direction
	r.portGrantsMu.RUnlock()
	if source == nil {
		return false, nil
	}
	granted := false
	seen := map[uint16]struct{}{}
	var collected []uint16
	for _, lp := range source(rootSessionID, projectID) {
		if direction == PortDirectionListen && !lp.Listen {
			continue
		}
		if direction == PortDirectionConnect && !lp.Connect {
			continue
		}
		if !lp.Valid() {
			continue
		}
		granted = true
		if lp.AnyPort {
			return true, nil
		}
		p, ok := lp.Number()
		if !ok {
			continue
		}
		if _, dup := seen[p]; !dup {
			seen[p] = struct{}{}
			collected = append(collected, p)
		}
	}
	if !granted {
		return false, nil
	}
	sort.Slice(collected, func(i, j int) bool { return collected[i] < collected[j] })
	return true, collected
}

// ReleaseRun clears one run's pending reviews.
func (r *SandboxPortGrantRuntime) ReleaseRun(rootSessionID string) {
	if r != nil {
		r.guard.releaseRun(rootSessionID)
	}
}

// ForgetSession releases pending review state when the chat is disposed.
func (r *SandboxPortGrantRuntime) ForgetSession(rootSessionID string) {
	if r == nil {
		return
	}
	r.guard.forgetSession(rootSessionID)
}
