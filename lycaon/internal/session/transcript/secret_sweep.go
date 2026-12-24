package transcript

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

// ApplyTrackedUserMessage publishes a managed reference for an unchanged opening message.
func (m *Service) ApplyTrackedUserMessage(ctx context.Context, sessionID string, before, tracked api.Message) error {
	existing, err := m.transcriptStore.GetMessage(ctx, sessionID, before.ID)
	if errors.Is(err, store.ErrMessageNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if existing.Role != api.MessageRoleUser || existing.Origin != api.MessageOriginUser ||
		existing.Seq != before.Seq || existing.Content != before.Content ||
		!slices.Equal(existing.ContentParts, before.ContentParts) {
		return nil
	}
	existing.Content, existing.ContentParts = tracked.Content, tracked.ContentParts
	existing.HostSecretRedaction = tracked.HostSecretRedaction
	stored, err := m.transcriptStore.ReplaceScreenedMessageIfCurrent(ctx, sessionID, existing.ID, existing)
	if err != nil {
		return err
	}
	if stored.ID != "" {
		m.PublishPatch(ctx, sessionID, stored)
	}
	return nil
}

var secretSweepLog = slog.With("component", "secret_sweep")

// sweepQueue serializes sweeps per session tree and collapses a burst into one
// follow-up pass. Reading a credential file harvests many values at once, and a
// sweep per value would have several passes rewriting the same rows at once.
type sweepQueue struct {
	mu      sync.Mutex
	active  map[string]bool
	pending map[string]uint64
	// base is the stamp floor per tree, read from the store once per process.
	base map[string]uint64
	// newest is the highest evidence revision asked for per tree.
	newest map[string]uint64
}

func (q *sweepQueue) latest(root string) uint64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	return max(q.newest[root], 1)
}

// claim reports whether the caller should run the sweep now. When one is
// already running for this tree, the request is folded into its follow-up.
func (q *sweepQueue) claim(root string, generation uint64) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.active == nil {
		q.active = map[string]bool{}
		q.pending = map[string]uint64{}
		q.newest = map[string]uint64{}
	}
	q.newest[root] = max(q.newest[root], generation)
	if q.active[root] {
		if generation > q.pending[root] {
			q.pending[root] = generation
		}
		return false
	}
	q.active[root] = true
	return true
}

// next returns the generation a follow-up pass must cover, if any.
func (q *sweepQueue) next(root string) (uint64, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if generation, ok := q.pending[root]; ok {
		delete(q.pending, root)
		return generation, true
	}
	delete(q.active, root)
	return 0, false
}

// baseFor returns the tree's stamp floor and whether it has been read yet.
func (q *sweepQueue) baseFor(root string) (uint64, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	base, ok := q.base[root]
	return base, ok
}

// raiseBase records the highest stamp floor.
func (q *sweepQueue) raiseBase(root string, base uint64) uint64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.base == nil {
		q.base = map[string]uint64{}
	}
	if held, ok := q.base[root]; ok && held > base {
		return held
	}
	q.base[root] = base
	return base
}

// SweepSettled finishes what a sweep left owed, once no turn of the chat is
// writing. A turn may store text it screened before a secret was known.
func (m *Service) SweepSettled(ctx context.Context, sessionID string) {
	if m == nil || m.storedText == nil {
		return
	}
	ctx = context.WithoutCancel(ctx)
	root, owed, err := m.storedText.OwedNow(ctx, sessionID)
	if err != nil {
		secretSweepLog.WarnContext(ctx, "could not read owed secret sweeps",
			"session_id", observability.ShortSessionID(sessionID), "error", err)
	}
	if owed {
		m.SweepSessionTree(ctx, root, m.secretSweeps.latest(root))
	}
}

// SweepSessionTree re-screens every declared stored copy of a session tree.
func (m *Service) SweepSessionTree(ctx context.Context, rootSessionID string, evidenceRevision uint64) {
	if m == nil || (m.sessionStore == nil || m.transcriptStore == nil || m.storedText == nil || m.turnStore == nil || m.people == nil) || m.redactMessageForStorage == nil || rootSessionID == "" {
		return
	}
	if !m.secretSweeps.claim(rootSessionID, evidenceRevision) {
		return
	}
	for {
		m.sweepSessionTreeOnce(ctx, rootSessionID, evidenceRevision)
		next, more := m.secretSweeps.next(rootSessionID)
		if !more {
			return
		}
		evidenceRevision = next
	}
}

// screenGeneration places local revisions above the persisted tree floor.
func (m *Service) screenGeneration(ctx context.Context, rootSessionID string, evidenceRevision uint64) (uint64, error) {
	base, ok := m.secretSweeps.baseFor(rootSessionID)
	if !ok {
		stamped, err := m.transcriptStore.MaxMessageScreenGenerationInTree(ctx, rootSessionID)
		if err != nil {
			return 0, err
		}
		base = m.secretSweeps.raiseBase(rootSessionID, stamped)
	}
	return base + evidenceRevision, nil
}

func (m *Service) sweepSessionTreeOnce(ctx context.Context, rootSessionID string, evidenceRevision uint64) {
	generation, err := m.screenGeneration(ctx, rootSessionID, evidenceRevision)
	if err != nil {
		secretSweepLog.WarnContext(ctx, "secret sweep could not read the screen generation floor",
			"root_session_id", observability.ShortSessionID(rootSessionID), "error", err)
		return
	}
	sessionIDs, err := m.sessionStore.SessionTreeIDs(ctx, rootSessionID)
	if err != nil {
		secretSweepLog.WarnContext(ctx, "secret sweep could not resolve the session tree",
			"root_session_id", observability.ShortSessionID(rootSessionID), "error", err)
		return
	}
	rewritten := 0
	for _, sessionID := range sessionIDs {
		n, err := m.sweepSession(ctx, rootSessionID, sessionID, generation)
		// Count successful rewrites even when a session reports an error.
		rewritten += n
		if err != nil {
			secretSweepLog.WarnContext(ctx, "secret sweep left rows unscreened in a session",
				"session_id", observability.ShortSessionID(sessionID), "error", err)
		}
	}
	if rewritten > 0 {
		secretSweepLog.InfoContext(ctx, "secret sweep rewrote stored rows",
			"root_session_id", observability.ShortSessionID(rootSessionID),
			"generation", generation, "rows", rewritten)
	}
}

// sweepSession rescreens one session's stored copies and returns how many it
// rewrote.
func (m *Service) sweepSession(ctx context.Context, rootSessionID, sessionID string, generation uint64) (int, error) {
	ctx = m.SecretContext(ctx, sessionID)
	if m.sweepEvidence != nil {
		projectID := secretmatch.AskAttributionFrom(ctx).ProjectID
		values, err := m.sweepEvidence(ctx, projectID, rootSessionID)
		if err != nil {
			// The durable matcher can still remove protected bytes without scoped references.
			secretSweepLog.WarnContext(ctx, "could not load scoped evidence for transcript sweep", "session_id", observability.ShortSessionID(sessionID), "error", err)
		} else {
			ctx = secretmatch.WithScreeningValues(ctx, values)
		}
	}
	return m.storedText.Sweep(ctx, sessionID, generation)
}

func (m *Service) sweepMessages(ctx context.Context, sessionID string, generation uint64) (int, error) {
	stale, err := m.transcriptStore.MessageIDsBelowScreenGeneration(ctx, sessionID, generation)
	if err != nil || len(stale) == 0 {
		return 0, err
	}
	staleIDs := make(map[string]struct{}, len(stale))
	for _, id := range stale {
		staleIDs[id] = struct{}{}
	}
	messages, err := m.transcriptStore.GetMessages(ctx, sessionID)
	if err != nil {
		return 0, err
	}
	rewritten := 0
	var failed error
	for _, msg := range messages {
		if _, ok := staleIDs[msg.ID]; !ok {
			continue
		}
		if err := ctx.Err(); err != nil {
			return rewritten, errors.Join(failed, err)
		}
		changed, err := m.rescreenStoredMessage(ctx, sessionID, msg, generation)
		if changed {
			rewritten++
		}
		if err != nil {
			// Failed rows stay unstamped while the pass continues.
			failed = errors.Join(failed, fmt.Errorf("message %s: %w", msg.ID, err))
		}
	}
	return rewritten, failed
}

// rescreenStoredMessage rewrites a row when current evidence changes it.
func (m *Service) rescreenStoredMessage(ctx context.Context, sessionID string, msg api.Message, generation uint64) (bool, error) {
	screened, changed := m.redactMessageForStorage(ctx, msg)
	if !changed {
		return false, m.transcriptStore.StampMessageScreenGeneration(ctx, sessionID, msg.ID, generation)
	}
	// Seq advances so a client holding the earlier row accepts the rewrite; ord
	// and ts are creation-time.
	screened.Seq = msg.Seq + 1
	if _, err := m.transcriptStore.ReplaceScreenedMessage(ctx, sessionID, msg.ID, screened); err != nil {
		return false, err
	}
	if err := m.transcriptStore.StampMessageScreenGeneration(ctx, sessionID, msg.ID, generation); err != nil {
		return true, err
	}
	// Observers render from the row, so a silent rewrite would leave a value on
	// screen that the store no longer holds.
	m.PublishPatch(ctx, sessionID, screened)
	return true, nil
}
