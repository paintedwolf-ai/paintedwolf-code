package approvalstate

import (
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/scopedstore"
)

// joinedToolCallIDCap bounds joined_tool_call_ids on the wire payload; joined_count
// may still grow past this.
const joinedToolCallIDCap = 32

// ToolApprovalCoalesce tracks pending reviews per chat.
type ToolApprovalCoalesce struct {
	mu sync.Mutex
	// byChat bounds per-session approval state; ForgetSession releases it.
	byChat scopedstore.LRU[*toolApprovalGuards]
}

type toolApprovalGuards struct {
	pending map[string]*toolApprovalPending // grantKey → entry
}

type toolApprovalPending struct {
	checkpointID string
	joinedCount  int
	toolCallIDs  []string
	// ready closes when card creation resolves. Reserving first coalesces concurrent asks.
	ready chan struct{}
}

// ToolApprovalCoalesceBegin is the outcome of consulting spam guards before minting a card.
type ToolApprovalCoalesceBegin int

const (
	// ToolApprovalCoalesceMint reserves a new card: RequestCheckpoint, then RegisterPending.
	ToolApprovalCoalesceMint ToolApprovalCoalesceBegin = iota
	// ToolApprovalCoalesceJoin waits on the card already open for grantKey.
	ToolApprovalCoalesceJoin
)

// NewToolApprovalCoalesce constructs empty guard state.
func NewToolApprovalCoalesce() *ToolApprovalCoalesce {
	return &ToolApprovalCoalesce{}
}

// ErrNoChatSession refuses coalescing without a chat session: an empty ID would
// be one key shared by every session that lacks one, so one answer could settle
// another session's card.
var ErrNoChatSession = errors.New("approval coalescing requires a chat session")

// chatKey is the per-chat state key. An empty chat session ID has none.
func chatKey(chatSessionID string) (string, bool) {
	chatSessionID = strings.TrimSpace(chatSessionID)
	return chatSessionID, chatSessionID != ""
}

// guards returns the chat's state, creating it. The caller has checked the key.
func (r *ToolApprovalCoalesce) guards(chat string) *toolApprovalGuards {
	g, ok := r.byChat.Load(chat)
	if !ok {
		g = &toolApprovalGuards{
			pending: make(map[string]*toolApprovalPending),
		}
		r.byChat.Store(chat, g)
	}
	return g
}

// Begin consults the exact pending action identity. A Mint caller
// follows RequestCheckpoint with RegisterPending, or AbortMint if the request fails.
func (r *ToolApprovalCoalesce) Begin(chatSessionID, grantKey string) (ToolApprovalCoalesceBegin, string, error) {
	chat, ok := chatKey(chatSessionID)
	if !ok {
		return ToolApprovalCoalesceMint, "", ErrNoChatSession
	}
	if r == nil {
		return ToolApprovalCoalesceMint, "", nil
	}
	grantKey = strings.TrimSpace(grantKey)
	r.mu.Lock()
	defer r.mu.Unlock()
	g := r.guards(chat)
	if grantKey != "" {
		if entry, pending := g.pending[grantKey]; pending && entry != nil {
			if id := strings.TrimSpace(entry.checkpointID); id != "" {
				return ToolApprovalCoalesceJoin, id, nil
			}
			// Wait for the matching card’s ID before reserving another.
			ready := entry.ready
			r.mu.Unlock()
			waitForMintReservation(ready)
			r.mu.Lock()
			if cur, ok := r.guards(chat).pending[grantKey]; ok && cur != nil {
				if id := strings.TrimSpace(cur.checkpointID); id != "" {
					return ToolApprovalCoalesceJoin, id, nil
				}
			}
			// Mint aborted — this caller takes over and reserves the next mint.
			r.guards(chat).pending[grantKey] = newMintReservation()
			return ToolApprovalCoalesceMint, "", nil
		}
	}
	if grantKey != "" {
		g.pending[grantKey] = newMintReservation()
	}
	return ToolApprovalCoalesceMint, "", nil
}

// mintWaitTimeout allows recovery from abandoned card creation.
const mintWaitTimeout = 10 * time.Second

func newMintReservation() *toolApprovalPending {
	return &toolApprovalPending{ready: make(chan struct{})}
}

// Card creation waits outside r.mu so registration can acquire the lock.
func waitForMintReservation(ready chan struct{}) {
	if ready == nil {
		return
	}
	timer := time.NewTimer(mintWaitTimeout)
	defer timer.Stop()
	select {
	case <-ready:
	case <-timer.C:
	}
}

// RegisterPending records checkpointID for grantKey after a successful mint.
func (r *ToolApprovalCoalesce) RegisterPending(chatSessionID, grantKey, checkpointID, toolCallID string) {
	chat, ok := chatKey(chatSessionID)
	if r == nil || !ok {
		return
	}
	grantKey = strings.TrimSpace(grantKey)
	checkpointID = strings.TrimSpace(checkpointID)
	toolCallID = strings.TrimSpace(toolCallID)
	if grantKey == "" || checkpointID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	g := r.guards(chat)
	entry := &toolApprovalPending{
		checkpointID: checkpointID,
		joinedCount:  1,
	}
	if toolCallID != "" {
		entry.toolCallIDs = []string{toolCallID}
	}
	// Carry the reservation's channel so waiters are released by this fill.
	if prev, ok := g.pending[grantKey]; ok && prev != nil && prev.ready != nil {
		entry.ready = prev.ready
	} else {
		entry.ready = make(chan struct{})
	}
	g.pending[grantKey] = entry
	closeReady(entry.ready)
}

// RestorePending reconstructs a persisted pending entry after restart.
// Persisted entries contain joined diagnostics and no mint reservation.
func (r *ToolApprovalCoalesce) RestorePending(chatSessionID, grantKey, checkpointID string, joinedCount int, toolCallIDs []string) {
	chat, ok := chatKey(chatSessionID)
	if r == nil || !ok {
		return
	}
	grantKey = strings.TrimSpace(grantKey)
	checkpointID = strings.TrimSpace(checkpointID)
	if grantKey == "" || checkpointID == "" {
		return
	}
	if joinedCount < 1 {
		joinedCount = 1
	}
	ids := append([]string(nil), toolCallIDs...)
	if len(ids) > joinedToolCallIDCap {
		ids = ids[:joinedToolCallIDCap]
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.guards(chat).pending[grantKey] = &toolApprovalPending{
		checkpointID: checkpointID,
		joinedCount:  joinedCount,
		toolCallIDs:  ids,
		ready:        closedReady(),
	}
}

func closedReady() chan struct{} {
	ready := make(chan struct{})
	close(ready)
	return ready
}

// closeReady closes a reservation channel at most once.
func closeReady(ready chan struct{}) {
	if ready == nil {
		return
	}
	select {
	case <-ready:
	default:
		close(ready)
	}
}

// AbortMint clears an unfilled exact-action reservation after Begin returned Mint.
func (r *ToolApprovalCoalesce) AbortMint(chatSessionID, grantKey string) {
	chat, ok := chatKey(chatSessionID)
	if r == nil || !ok {
		return
	}
	grantKey = strings.TrimSpace(grantKey)
	if grantKey == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	g := r.guards(chat)
	if entry, ok := g.pending[grantKey]; ok && entry != nil && strings.TrimSpace(entry.checkpointID) == "" {
		closeReady(entry.ready)
		delete(g.pending, grantKey)
	}
}

// ClearPending drops the pending entry for grantKey after the mint checkpoint resolves.
func (r *ToolApprovalCoalesce) ClearPending(chatSessionID, grantKey string) {
	chat, ok := chatKey(chatSessionID)
	if r == nil || !ok {
		return
	}
	grantKey = strings.TrimSpace(grantKey)
	if grantKey == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	g := r.guards(chat)
	if entry, ok := g.pending[grantKey]; ok && entry != nil {
		closeReady(entry.ready)
	}
	delete(g.pending, grantKey)
}

// ForgetSession clears pending actions for the chat.
func (r *ToolApprovalCoalesce) ForgetSession(chatSessionID string) {
	chat, ok := chatKey(chatSessionID)
	if r == nil || !ok {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.byChat.Delete(chat)
}

// NoteJoin records a joiner for the pending grantKey and returns the new joined_count.
func (r *ToolApprovalCoalesce) NoteJoin(chatSessionID, grantKey, toolCallID string) int {
	chat, ok := chatKey(chatSessionID)
	if r == nil || !ok {
		return 0
	}
	grantKey = strings.TrimSpace(grantKey)
	toolCallID = strings.TrimSpace(toolCallID)
	if grantKey == "" {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.guards(chat).pending[grantKey]
	if !ok || entry == nil {
		return 0
	}
	entry.joinedCount++
	if toolCallID != "" && len(entry.toolCallIDs) < joinedToolCallIDCap {
		entry.toolCallIDs = append(entry.toolCallIDs, toolCallID)
	}
	return entry.joinedCount
}

// JoinedCount returns the current waiter count for a pending grantKey (0 if none).
func (r *ToolApprovalCoalesce) JoinedCount(chatSessionID, grantKey string) int {
	chat, ok := chatKey(chatSessionID)
	if r == nil || !ok {
		return 0
	}
	grantKey = strings.TrimSpace(grantKey)
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.guards(chat).pending[grantKey]
	if !ok || entry == nil {
		return 0
	}
	return entry.joinedCount
}

// JoinedToolCallIDs returns a copy of the capped tool_call id list for a pending key.
func (r *ToolApprovalCoalesce) JoinedToolCallIDs(chatSessionID, grantKey string) []string {
	chat, ok := chatKey(chatSessionID)
	if r == nil || !ok {
		return nil
	}
	grantKey = strings.TrimSpace(grantKey)
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.guards(chat).pending[grantKey]
	if !ok || entry == nil || len(entry.toolCallIDs) == 0 {
		return nil
	}
	return append([]string(nil), entry.toolCallIDs...)
}
