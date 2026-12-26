package approvalstate

import (
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/identitykey"
	"github.com/lycaon/lycaon/internal/scopedstore"
)

// SandboxAskBegin is the outcome of consulting the spam guards before minting a card.
type SandboxAskBegin int

const (
	// SandboxAskMint reserves a new checkpoint.
	SandboxAskMint SandboxAskBegin = iota
	// SandboxAskJoin waits on the checkpoint already open for this key.
	SandboxAskJoin
	// SandboxAskSkipToolCall marks an invocation whose ask was already handled.
	SandboxAskSkipToolCall
	// SandboxAskNoChat refuses an ask that names no chat session; nothing is minted.
	SandboxAskNoChat
)

type publishLockEntry struct {
	mu   sync.Mutex
	refs int
}

type activeAskEntry struct {
	count int
	done  chan struct{}
}

type sandboxGuardState struct {
	pending      map[string]string // normalized key → checkpointID
	activeAsks   map[string]*activeAskEntry
	publishLocks map[string]*publishLockEntry
	toolCallSeen scopedstore.LRU[struct{}]
}

// sandboxAskGuard coalesces pending asks per chat.
type sandboxAskGuard struct {
	mu        sync.Mutex
	bySession map[identitykey.Key]*sandboxGuardState
	// normalizeKey canonicalizes a capability's key vocabulary. A capability
	// whose keys are already canonical leaves it nil.
	normalizeKey func(string) string
}

func (g *sandboxAskGuard) key(raw string) string {
	if g.normalizeKey == nil {
		return raw
	}
	return g.normalizeKey(raw)
}

// state returns the chat's guard state, creating it. An empty chat session ID
// has no state.
func (g *sandboxAskGuard) state(sessionID string) (*sandboxGuardState, bool) {
	chat, err := identitykey.Of(sessionID)
	if err != nil {
		return nil, false
	}
	st, ok := g.bySession[chat]
	if !ok {
		if g.bySession == nil {
			g.bySession = make(map[identitykey.Key]*sandboxGuardState)
		}
		st = &sandboxGuardState{
			pending:      make(map[string]string),
			activeAsks:   make(map[string]*activeAskEntry),
			publishLocks: make(map[string]*publishLockEntry),
		}
		g.bySession[chat] = st
	}
	return st, true
}

// begin reserves an invocation before checkpoint creation.
func (g *sandboxAskGuard) begin(sessionID, rawKey, toolCallID string) (SandboxAskBegin, string) {
	if g == nil {
		return SandboxAskMint, ""
	}
	key := g.key(rawKey)
	toolCallID = strings.TrimSpace(toolCallID)
	g.mu.Lock()
	defer g.mu.Unlock()
	st, ok := g.state(sessionID)
	if !ok {
		return SandboxAskNoChat, ""
	}
	if key != "" {
		if id, pending := st.pending[key]; pending && strings.TrimSpace(id) != "" {
			return SandboxAskJoin, id
		}
	}
	if toolCallID != "" {
		if _, seen := st.toolCallSeen.Load(toolCallID); seen {
			return SandboxAskSkipToolCall, ""
		}
		st.toolCallSeen.Store(toolCallID, struct{}{})
	}
	return SandboxAskMint, ""
}

// registerPending records the checkpoint now open for a key after a successful mint.
func (g *sandboxAskGuard) registerPending(sessionID, rawKey, checkpointID string) {
	if g == nil {
		return
	}
	key := g.key(rawKey)
	checkpointID = strings.TrimSpace(checkpointID)
	if key == "" || checkpointID == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if st, ok := g.state(sessionID); ok {
		st.pending[key] = checkpointID
	}
}

// abortMint clears a tool_call reservation when RequestCheckpoint fails after a mint.
func (g *sandboxAskGuard) abortMint(sessionID, toolCallID string) {
	if g == nil {
		return
	}
	toolCallID = strings.TrimSpace(toolCallID)
	if toolCallID == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if st, ok := g.state(sessionID); ok {
		st.toolCallSeen.Delete(toolCallID)
	}
}

// lockPublish serializes checkpoint publication per (sessionID, key) so
// overlapping asks cannot both mint before either calls registerPending.
func (g *sandboxAskGuard) lockPublish(sessionID, rawKey string) func() {
	if g == nil {
		return func() {}
	}
	key := g.key(rawKey)
	if key == "" {
		return func() {}
	}
	g.mu.Lock()
	st, ok := g.state(sessionID)
	if !ok {
		g.mu.Unlock()
		return func() {}
	}
	entry, ok := st.publishLocks[key]
	if !ok {
		entry = &publishLockEntry{}
		st.publishLocks[key] = entry
	}
	entry.refs++
	g.mu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		g.mu.Lock()
		entry.refs--
		if entry.refs == 0 && st.publishLocks[key] == entry {
			delete(st.publishLocks, key)
		}
		g.mu.Unlock()
	}
}

// finish clears the pending checkpoint after resolution.
func (g *sandboxAskGuard) finish(sessionID, rawKey string) {
	if g == nil {
		return
	}
	key := g.key(rawKey)
	if key == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if st, ok := g.state(sessionID); ok {
		delete(st.pending, key)
	}
}

// finishCheckpoint clears the pending checkpoint only when it still matches checkpointID.
func (g *sandboxAskGuard) finishCheckpoint(sessionID, rawKey, checkpointID string) {
	if g == nil {
		return
	}
	key := g.key(rawKey)
	checkpointID = strings.TrimSpace(checkpointID)
	if key == "" || checkpointID == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if st, ok := g.state(sessionID); ok && st.pending[key] == checkpointID {
		delete(st.pending, key)
	}
}

// releaseRun drops a session's pending asks when its run stops.
func (g *sandboxAskGuard) releaseRun(sessionID string) {
	g.forgetSession(sessionID)
}

// enterAsk records an in-flight ask for (sessionID, rawKey) and returns a
// release function whose last caller closes the waitable end channel.
func (g *sandboxAskGuard) enterAsk(sessionID, rawKey string) func() {
	if g == nil {
		return func() {}
	}
	key := g.key(rawKey)
	if key == "" {
		return func() {}
	}
	g.mu.Lock()
	st, ok := g.state(sessionID)
	if !ok {
		g.mu.Unlock()
		return func() {}
	}
	entry := st.activeAsks[key]
	if entry == nil {
		entry = &activeAskEntry{done: make(chan struct{})}
		st.activeAsks[key] = entry
	}
	entry.count++
	g.mu.Unlock()

	return sync.OnceFunc(func() {
		g.mu.Lock()
		entry.count--
		if entry.count <= 0 {
			if st.activeAsks[key] == entry {
				delete(st.activeAsks, key)
				close(entry.done)
			}
		}
		g.mu.Unlock()
	})
}

// activeAskDone returns a channel closed when the current in-flight ask for
// (sessionID, rawKey) ends, or nil when nobody is asking for that key.
func (g *sandboxAskGuard) activeAskDone(sessionID, rawKey string) <-chan struct{} {
	if g == nil {
		return nil
	}
	key := g.key(rawKey)
	if key == "" {
		return nil
	}
	chat, err := identitykey.Of(sessionID)
	if err != nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	st := g.bySession[chat]
	if st == nil {
		return nil
	}
	if entry := st.activeAsks[key]; entry != nil {
		return entry.done
	}
	return nil
}

// forgetSession releases every guard and grant for one session.
func (g *sandboxAskGuard) forgetSession(sessionID string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if chat, err := identitykey.Of(sessionID); err == nil {
		if st := g.bySession[chat]; st != nil {
			for key, entry := range st.activeAsks {
				delete(st.activeAsks, key)
				close(entry.done)
			}
		}
		delete(g.bySession, chat)
	}
}

// AskGate is the guard surface a broker drives.
type AskGate interface {
	LockPublish(chatSessionID, key string) func()
	Begin(chatSessionID, key, toolCallID string) (SandboxAskBegin, string)
	RegisterPending(chatSessionID, key, checkpointID string)
	AbortMint(chatSessionID, toolCallID string)
	Finish(chatSessionID, key string)
	FinishCheckpoint(chatSessionID, key, checkpointID string)
}

// ActiveAskTracker records in-flight path asks with a waitable end.
type ActiveAskTracker interface {
	EnterAsk(chatSessionID, key string) func()
	ActiveAskDone(chatSessionID, key string) <-chan struct{}
}
