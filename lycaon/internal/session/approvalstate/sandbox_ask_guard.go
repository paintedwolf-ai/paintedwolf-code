package approvalstate

import (
	"errors"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/identitykey"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/scopedstore"
)

// ErrInvalidAskKey reports an unusable approval question key.
var ErrInvalidAskKey = errors.New("sandbox ask key is invalid")

// AskKind identifies the family of a sandbox approval question.
type AskKind string

const (
	AskKindWritePath       AskKind = "write_path"
	AskKindCreateDirectory AskKind = "create_directory"
	AskKindReadPath        AskKind = "read_path"
	AskKindControlPlane    AskKind = "control_plane"
	AskKindPort            AskKind = "port"
)

// SharesCard reports whether two distinct calls for this kind may share one open card.
// Control-plane permissions hold for one call only and never share a card.
func (k AskKind) SharesCard() bool {
	return k != AskKindControlPlane
}

// AskKey is the typed two-part identity of one approval question.
// Paths are canonicalized at key construction; the guard compares keys directly.
type AskKey struct {
	Kind    AskKind
	Subject string
}

// Valid reports whether k names a concrete kind and non-empty subject.
func (k AskKey) Valid() bool {
	return k.Kind != "" && strings.TrimSpace(k.Subject) != ""
}

// SharesCard reports whether two distinct calls for k may share an open card.
func (k AskKey) SharesCard() bool {
	return k.Valid() && k.Kind.SharesCard()
}

// ReviewKey formats k as a review-suppression key for askFamily.
func (k AskKey) ReviewKey(askFamily string) string {
	switch k.Kind {
	case AskKindCreateDirectory:
		return "sandbox:" + askFamily + ":create-directory:" + k.Subject
	case AskKindControlPlane:
		return "sandbox:" + askFamily + ":control-plane/" + k.Subject
	default:
		return "sandbox:" + askFamily + ":" + k.Subject
	}
}

func pathAskKey(kind AskKind, rawPath string) (AskKey, error) {
	canon := pathgrant.Canonical(rawPath)
	if canon == "" {
		return AskKey{}, ErrInvalidAskKey
	}
	return AskKey{Kind: kind, Subject: canon}, nil
}

// WritePathAskKey builds a canonical write-root ask key.
func WritePathAskKey(rawPath string) (AskKey, error) {
	return pathAskKey(AskKindWritePath, rawPath)
}

// CreateDirectoryAskKey builds a canonical missing-directory ask key.
func CreateDirectoryAskKey(rawPath string) (AskKey, error) {
	return pathAskKey(AskKindCreateDirectory, rawPath)
}

// ReadPathAskKey builds a canonical protected-read ask key.
func ReadPathAskKey(rawPath string) (AskKey, error) {
	return pathAskKey(AskKindReadPath, rawPath)
}

// ControlPlaneAskKey builds a control-plane access ask key from its action digest.
func ControlPlaneAskKey(digest string) (AskKey, error) {
	subject := strings.TrimSpace(digest)
	if subject == "" {
		return AskKey{}, ErrInvalidAskKey
	}
	return AskKey{Kind: AskKindControlPlane, Subject: subject}, nil
}

// PortAskKey builds a local-network port ask key.
func PortAskKey(subject string) (AskKey, error) {
	subject = strings.TrimSpace(subject)
	if subject == "" {
		return AskKey{}, ErrInvalidAskKey
	}
	return AskKey{Kind: AskKindPort, Subject: subject}, nil
}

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
	// SandboxAskInvalidKey refuses an ask with an empty or unusable key.
	SandboxAskInvalidKey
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
	pending      map[AskKey]string // key → checkpointID
	activeAsks   map[AskKey]*activeAskEntry
	publishLocks map[AskKey]*publishLockEntry
	toolCallSeen scopedstore.LRU[struct{}]
}

// sandboxAskGuard coalesces pending asks per chat.
type sandboxAskGuard struct {
	mu        sync.Mutex
	bySession map[identitykey.Key]*sandboxGuardState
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
			pending:      make(map[AskKey]string),
			activeAsks:   make(map[AskKey]*activeAskEntry),
			publishLocks: make(map[AskKey]*publishLockEntry),
		}
		g.bySession[chat] = st
	}
	return st, true
}

// begin reserves an invocation before checkpoint creation.
func (g *sandboxAskGuard) begin(sessionID string, key AskKey, toolCallID string) (SandboxAskBegin, string) {
	if !key.Valid() {
		return SandboxAskInvalidKey, ""
	}
	if g == nil {
		return SandboxAskMint, ""
	}
	toolCallID = strings.TrimSpace(toolCallID)
	g.mu.Lock()
	defer g.mu.Unlock()
	st, ok := g.state(sessionID)
	if !ok {
		return SandboxAskNoChat, ""
	}
	if key.SharesCard() {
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

// registerPending records the checkpoint now open for a shareable key after a successful mint.
func (g *sandboxAskGuard) registerPending(sessionID string, key AskKey, checkpointID string) {
	if g == nil || !key.SharesCard() {
		return
	}
	checkpointID = strings.TrimSpace(checkpointID)
	if checkpointID == "" {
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
func (g *sandboxAskGuard) lockPublish(sessionID string, key AskKey) (func(), error) {
	if !key.Valid() {
		return func() {}, ErrInvalidAskKey
	}
	if g == nil {
		return func() {}, nil
	}
	g.mu.Lock()
	st, ok := g.state(sessionID)
	if !ok {
		g.mu.Unlock()
		return func() {}, nil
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
	}, nil
}

// finish clears the pending checkpoint after resolution.
func (g *sandboxAskGuard) finish(sessionID string, key AskKey) {
	if g == nil || !key.Valid() {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if st, ok := g.state(sessionID); ok {
		delete(st.pending, key)
	}
}

// finishCheckpoint clears the pending checkpoint only when it still matches checkpointID.
func (g *sandboxAskGuard) finishCheckpoint(sessionID string, key AskKey, checkpointID string) {
	if g == nil || !key.Valid() {
		return
	}
	checkpointID = strings.TrimSpace(checkpointID)
	if checkpointID == "" {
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

// enterAsk records an in-flight ask for (sessionID, key) and returns a
// release function whose last caller closes the waitable end channel.
func (g *sandboxAskGuard) enterAsk(sessionID string, key AskKey) func() {
	if g == nil || !key.Valid() {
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
// (sessionID, key) ends, or nil when nobody is asking for that key.
func (g *sandboxAskGuard) activeAskDone(sessionID string, key AskKey) <-chan struct{} {
	if g == nil || !key.Valid() {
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
	LockPublish(chatSessionID string, key AskKey) (func(), error)
	Begin(chatSessionID string, key AskKey, toolCallID string) (SandboxAskBegin, string)
	RegisterPending(chatSessionID string, key AskKey, checkpointID string)
	AbortMint(chatSessionID, toolCallID string)
	Finish(chatSessionID string, key AskKey)
	FinishCheckpoint(chatSessionID string, key AskKey, checkpointID string)
}

// ActiveAskTracker records in-flight path asks with a waitable end.
type ActiveAskTracker interface {
	EnterAsk(chatSessionID string, key AskKey) func()
	ActiveAskDone(chatSessionID string, key AskKey) <-chan struct{}
}
