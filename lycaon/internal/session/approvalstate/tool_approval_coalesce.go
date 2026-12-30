package approvalstate

import (
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/identitykey"
	"github.com/lycaon/lycaon/internal/scopedstore"
)

// joinedToolCallIDCap bounds joined_tool_call_ids on the wire payload; joined_count
// may still grow past this.
const joinedToolCallIDCap = 32

// ToolApprovalCoalesce tracks pending reviews per chat.
type ToolApprovalCoalesce struct {
	mu sync.Mutex
	// byChat bounds per-session approval state; ForgetSession releases it.
	byChat          scopedstore.LRU[*toolApprovalGuards]
	nextReservation uint64
	now             func() time.Time
	wait            func(ready chan struct{}, wait time.Duration)
}

type toolApprovalGuards struct {
	pending map[string]*toolApprovalPending // grantKey → entry
}

type toolApprovalPending struct {
	reservationID uint64
	checkpointID  string
	joinedCount   int
	toolCallIDs   []string
	// createdAt records when the mint reservation was made for abandonment timeouts.
	createdAt time.Time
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

// guards returns the chat's state, creating it. The caller has checked the key.
func (r *ToolApprovalCoalesce) guards(chat identitykey.Key) *toolApprovalGuards {
	g, ok := r.byChat.Load(chat.String())
	if !ok {
		g = &toolApprovalGuards{
			pending: make(map[string]*toolApprovalPending),
		}
		r.byChat.Store(chat.String(), g)
	}
	return g
}

func (r *ToolApprovalCoalesce) clockNow() time.Time {
	if r != nil && r.now != nil {
		return r.now()
	}
	return time.Now()
}

func (r *ToolApprovalCoalesce) waitReservation(ready chan struct{}, wait time.Duration) {
	if r != nil && r.wait != nil {
		r.wait(ready, wait)
		return
	}
	waitForMintReservation(ready, wait)
}

// Begin consults the exact pending action identity. A Mint caller
// receives a monotonic reservation token to pass to RegisterPending or AbortMint
// so a late answer cannot touch a newer reservation.
func (r *ToolApprovalCoalesce) Begin(chatSessionID, grantKey string) (ToolApprovalCoalesceBegin, string, uint64, error) {
	chat, err := identitykey.Of(chatSessionID)
	if err != nil {
		return ToolApprovalCoalesceMint, "", 0, ErrNoChatSession
	}
	if r == nil {
		return ToolApprovalCoalesceMint, "", 0, nil
	}
	grantKey = strings.TrimSpace(grantKey)
	r.mu.Lock()
	defer r.mu.Unlock()
	if grantKey != "" {
		for {
			g := r.guards(chat)
			entry, pending := g.pending[grantKey]
			if !pending || entry == nil {
				res := r.newMintReservationLocked(r.clockNow())
				g.pending[grantKey] = res
				return ToolApprovalCoalesceMint, "", res.reservationID, nil
			}
			if id := strings.TrimSpace(entry.checkpointID); id != "" {
				return ToolApprovalCoalesceJoin, id, 0, nil
			}
			now := r.clockNow()
			remaining := mintWaitTimeout
			if !entry.createdAt.IsZero() {
				remaining = mintWaitTimeout - now.Sub(entry.createdAt)
			}
			if remaining <= 0 {
				// Abandoned reservation timed out — replace it and mint.
				res := r.newMintReservationLocked(now)
				g.pending[grantKey] = res
				return ToolApprovalCoalesceMint, "", res.reservationID, nil
			}
			// Wait for the matching card’s ID before reserving another.
			ready := entry.ready
			r.mu.Unlock()
			r.waitReservation(ready, remaining)
			r.mu.Lock()
		}
	}
	return ToolApprovalCoalesceMint, "", 0, nil
}

// mintWaitTimeout allows recovery from abandoned card creation.
const mintWaitTimeout = 10 * time.Second

func (r *ToolApprovalCoalesce) newMintReservationLocked(createdAt time.Time) *toolApprovalPending {
	r.nextReservation++
	res := newMintReservation(createdAt)
	res.reservationID = r.nextReservation
	return res
}

func newMintReservation(createdAt time.Time) *toolApprovalPending {
	return &toolApprovalPending{createdAt: createdAt, ready: make(chan struct{})}
}

// Card creation waits outside r.mu so registration can acquire the lock.
func waitForMintReservation(ready chan struct{}, wait time.Duration) {
	if ready == nil || wait <= 0 {
		return
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ready:
	case <-timer.C:
	}
}

// RegisterPending records checkpointID for grantKey only when reservationID
// matches the current unfilled reservation (or, when reservationID is 0, only
// when no entry currently exists for grantKey).
func (r *ToolApprovalCoalesce) RegisterPending(chatSessionID, grantKey string, reservationID uint64, checkpointID, toolCallID string) bool {
	chat, err := identitykey.Of(chatSessionID)
	if r == nil || err != nil {
		return false
	}
	grantKey = strings.TrimSpace(grantKey)
	checkpointID = strings.TrimSpace(checkpointID)
	toolCallID = strings.TrimSpace(toolCallID)
	if grantKey == "" || checkpointID == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	g := r.guards(chat)
	prev, ok := g.pending[grantKey]
	if reservationID == 0 {
		if ok && prev != nil {
			return false
		}
	} else {
		if !ok || prev == nil || prev.reservationID != reservationID || strings.TrimSpace(prev.checkpointID) != "" {
			return false
		}
	}
	entry := &toolApprovalPending{
		reservationID: reservationID,
		checkpointID:  checkpointID,
		joinedCount:   1,
	}
	if toolCallID != "" {
		entry.toolCallIDs = []string{toolCallID}
	}
	// Carry the reservation's channel so waiters are released by this fill.
	if ok && prev != nil && prev.ready != nil {
		entry.ready = prev.ready
	} else {
		entry.ready = make(chan struct{})
	}
	g.pending[grantKey] = entry
	closeReady(entry.ready)
	return true
}

// RestorePending reconstructs a persisted pending entry after restart.
// Persisted entries contain joined diagnostics and no mint reservation.
func (r *ToolApprovalCoalesce) RestorePending(chatSessionID, grantKey, checkpointID string, joinedCount int, toolCallIDs []string) {
	chat, err := identitykey.Of(chatSessionID)
	if r == nil || err != nil {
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

// AbortMint clears an unfilled exact-action reservation only when its
// reservation token matches a non-zero reservationID.
func (r *ToolApprovalCoalesce) AbortMint(chatSessionID, grantKey string, reservationID uint64) {
	chat, err := identitykey.Of(chatSessionID)
	if r == nil || err != nil || reservationID == 0 {
		return
	}
	grantKey = strings.TrimSpace(grantKey)
	if grantKey == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	g := r.guards(chat)
	if entry, ok := g.pending[grantKey]; ok && entry != nil && strings.TrimSpace(entry.checkpointID) == "" && entry.reservationID == reservationID {
		closeReady(entry.ready)
		delete(g.pending, grantKey)
	}
}

// ClearPending drops the pending entry for grantKey only when it still holds checkpointID.
func (r *ToolApprovalCoalesce) ClearPending(chatSessionID, grantKey, checkpointID string) {
	chat, err := identitykey.Of(chatSessionID)
	if r == nil || err != nil {
		return
	}
	grantKey = strings.TrimSpace(grantKey)
	checkpointID = strings.TrimSpace(checkpointID)
	if grantKey == "" || checkpointID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	g := r.guards(chat)
	if entry, ok := g.pending[grantKey]; ok && entry != nil && strings.TrimSpace(entry.checkpointID) == checkpointID {
		closeReady(entry.ready)
		delete(g.pending, grantKey)
	}
}

// ForgetSession clears pending actions for the chat and wakes any waiters on
// open reservations.
func (r *ToolApprovalCoalesce) ForgetSession(chatSessionID string) {
	chat, err := identitykey.Of(chatSessionID)
	if r == nil || err != nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if g, ok := r.byChat.Load(chat.String()); ok && g != nil {
		for _, entry := range g.pending {
			if entry != nil {
				closeReady(entry.ready)
			}
		}
	}
	r.byChat.Delete(chat.String())
}

// NoteJoin records a joiner for the pending grantKey and returns the new joined_count.
func (r *ToolApprovalCoalesce) NoteJoin(chatSessionID, grantKey, toolCallID string) int {
	chat, err := identitykey.Of(chatSessionID)
	if r == nil || err != nil {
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
	chat, err := identitykey.Of(chatSessionID)
	if r == nil || err != nil {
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
	chat, err := identitykey.Of(chatSessionID)
	if r == nil || err != nil {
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
