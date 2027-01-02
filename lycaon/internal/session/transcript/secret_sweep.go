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
	stored, changed, err := m.transcriptStore.RescreenMessage(ctx, sessionID, before.ID, func(msg *api.Message) (bool, error) {
		if msg.Role != api.MessageRoleUser || msg.Origin != api.MessageOriginUser ||
			msg.Seq != before.Seq || msg.Content != before.Content ||
			!slices.Equal(msg.ContentParts, before.ContentParts) {
			return false, nil
		}
		msg.Content, msg.ContentParts = tracked.Content, tracked.ContentParts
		msg.HostSecretRedaction = tracked.HostSecretRedaction
		return true, nil
	})
	if errors.Is(err, store.ErrMessageNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if changed {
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
}

// claim reports whether the caller should run the sweep now. When one is
// already running for this tree, the request is folded into its follow-up.
func (q *sweepQueue) claim(root string, generation uint64) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.active == nil {
		q.active = map[string]bool{}
		q.pending = map[string]uint64{}
	}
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

// SweepSessionTree re-screens a tree's messages, its recorded results and the
// search index of both. Other stored copies keep their write-time screening.
func (m *Service) SweepSessionTree(ctx context.Context, rootSessionID string, evidenceRevision uint64) {
	if m == nil || (m.sessionStore == nil || m.transcriptStore == nil || m.results == nil || m.turnStore == nil || m.people == nil) || m.redactMessageForStorage == nil || rootSessionID == "" {
		return
	}
	if !m.secretSweeps.claim(rootSessionID, evidenceRevision) {
		return
	}
	for {
		secretSweep{service: m, root: rootSessionID}.run(ctx, evidenceRevision)
		next, more := m.secretSweeps.next(rootSessionID)
		if !more {
			return
		}
		evidenceRevision = next
	}
}

// secretSweep is one pass over the session tree of root.
type secretSweep struct {
	service    *Service
	root       string
	generation uint64
}

// screenGeneration places local revisions above the persisted tree floor.
func (s secretSweep) screenGeneration(ctx context.Context, evidenceRevision uint64) (uint64, error) {
	base, ok := s.service.secretSweeps.baseFor(s.root)
	if !ok {
		stamped, err := s.service.transcriptStore.MaxMessageScreenGenerationInTree(ctx, s.root)
		if err != nil {
			return 0, err
		}
		base = s.service.secretSweeps.raiseBase(s.root, stamped)
	}
	return base + evidenceRevision, nil
}

func (s secretSweep) run(ctx context.Context, evidenceRevision uint64) {
	generation, err := s.screenGeneration(ctx, evidenceRevision)
	if err != nil {
		secretSweepLog.WarnContext(ctx, "secret sweep could not read the screen generation floor",
			"root_session_id", observability.ShortSessionID(s.root), "error", err)
		return
	}
	s.generation = generation
	sessionIDs, err := s.service.sessionStore.SessionTreeIDs(ctx, s.root)
	if err != nil {
		secretSweepLog.WarnContext(ctx, "secret sweep could not resolve the session tree",
			"root_session_id", observability.ShortSessionID(s.root), "error", err)
		return
	}
	rewritten := 0
	for _, sessionID := range sessionIDs {
		n, err := s.sweepSession(ctx, sessionID)
		// Count successful rewrites even when a session reports an error.
		rewritten += n
		if err != nil {
			secretSweepLog.WarnContext(ctx, "secret sweep left rows unscreened in a session",
				"session_id", observability.ShortSessionID(sessionID), "error", err)
		}
	}
	if rewritten > 0 {
		secretSweepLog.InfoContext(ctx, "secret sweep rewrote stored rows",
			"root_session_id", observability.ShortSessionID(s.root),
			"generation", generation, "rows", rewritten)
	}
}

// sweepSession rescreens one session's results and stale messages, returning
// the rewrite count.
func (s secretSweep) sweepSession(ctx context.Context, sessionID string) (int, error) {
	ctx = s.service.SecretContext(ctx, sessionID)
	if s.service.sweepEvidence != nil {
		projectID := secretmatch.AskAttributionFrom(ctx).ProjectID
		values, err := s.service.sweepEvidence(ctx, projectID, s.root)
		if err != nil {
			// The durable matcher can still remove protected bytes without scoped references.
			secretSweepLog.WarnContext(ctx, "could not load scoped evidence for transcript sweep", "session_id", observability.ShortSessionID(sessionID), "error", err)
		} else {
			ctx = secretmatch.WithScreeningValues(ctx, values)
		}
	}
	// Results carry no stamp: every pass screens them all, so a stamped message
	// never hides an unscreened result.
	results, resultErr := s.service.results.RescreenEvidence(ctx, sessionID)
	messages, messageErr := s.sweepMessages(ctx, sessionID)
	return results + messages, errors.Join(resultErr, messageErr)
}

func (s secretSweep) sweepMessages(ctx context.Context, sessionID string) (int, error) {
	stale, err := s.service.transcriptStore.MessageIDsBelowScreenGeneration(ctx, sessionID, s.generation)
	if err != nil || len(stale) == 0 {
		return 0, err
	}
	staleIDs := make(map[string]struct{}, len(stale))
	for _, id := range stale {
		staleIDs[id] = struct{}{}
	}
	messages, err := s.service.transcriptStore.GetMessages(ctx, sessionID)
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
		changed, err := s.rescreenStoredMessage(ctx, sessionID, msg)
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

// rescreenStoredMessage rewrites a row when current evidence changes it. A row
// written since msg was read has passed the same screen on its way in.
func (s secretSweep) rescreenStoredMessage(ctx context.Context, sessionID string, msg api.Message) (bool, error) {
	if _, changed := s.service.redactMessageForStorage(ctx, msg); !changed {
		return false, s.service.transcriptStore.StampMessageScreenGeneration(ctx, sessionID, msg.ID, s.generation)
	}
	stored, rewritten, err := s.service.transcriptStore.RescreenMessage(ctx, sessionID, msg.ID, func(row *api.Message) (bool, error) {
		screened, changed := s.service.redactMessageForStorage(ctx, *row)
		*row = screened
		return changed, nil
	})
	if err != nil {
		return false, err
	}
	if err := s.service.transcriptStore.StampMessageScreenGeneration(ctx, sessionID, msg.ID, s.generation); err != nil {
		return rewritten, err
	}
	if rewritten {
		// Observers render from the row, so a silent rewrite would leave a value on
		// screen that the store no longer holds.
		s.service.PublishPatch(ctx, sessionID, stored)
	}
	return rewritten, nil
}
