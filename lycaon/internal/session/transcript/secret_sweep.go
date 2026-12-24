package transcript

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/storedtext"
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
	mu sync.Mutex
	// active holds the running sweep per tree, closed at its end.
	active  map[string]chan struct{}
	pending map[string]uint64
	// announced sweeps have not run yet.
	announced map[string]uint64
	// news closes at the next announcement.
	news chan struct{}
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

func (q *sweepQueue) announce(root string, generation uint64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.announced == nil {
		q.announced = map[string]uint64{}
	}
	q.announced[root] = max(q.announced[root], generation)
	if q.news != nil {
		close(q.news)
		q.news = nil
	}
}

func (q *sweepQueue) nextAnnouncement() <-chan struct{} {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.news == nil {
		q.news = make(chan struct{})
	}
	return q.news
}

func (q *sweepQueue) announcement(root string) (uint64, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	generation, ok := q.announced[root]
	return generation, ok
}

func (q *sweepQueue) announcedChats() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	return slices.Sorted(maps.Keys(q.announced))
}

// claim reports whether the caller should run the sweep now. When one is
// already running for this tree, the request is folded into its follow-up.
func (q *sweepQueue) claim(root string, generation uint64) (running chan struct{}, claimed bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.active == nil {
		q.active = map[string]chan struct{}{}
		q.pending = map[string]uint64{}
		q.newest = map[string]uint64{}
	}
	q.newest[root] = max(q.newest[root], generation)
	if running := q.active[root]; running != nil {
		if generation > q.pending[root] {
			q.pending[root] = generation
		}
		return running, false
	}
	q.active[root] = make(chan struct{})
	return q.active[root], true
}

// next returns the generation a follow-up pass must cover, if any.
func (q *sweepQueue) next(root string, swept uint64) (uint64, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if generation, ok := q.announced[root]; ok && generation <= swept {
		delete(q.announced, root)
	}
	if generation, ok := q.pending[root]; ok {
		delete(q.pending, root)
		return generation, true
	}
	close(q.active[root])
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

// ReopenFindings returns what unfinished sweeps kept to memory after a start.
func (m *Service) ReopenFindings(ctx context.Context) error { return m.storedText.Reopen(ctx) }

// AnnounceSweeps names the sweep of each chat of a project that was not
// screened against what is known now. Opening such a chat runs its sweep first.
func (m *Service) AnnounceSweeps(ctx context.Context, projectID string, advance func(rootSessionID string) uint64) error {
	chats, err := m.storedText.Unscreened(ctx, projectID)
	if err != nil {
		return err
	}
	for _, chat := range chats {
		m.secretSweeps.announce(chat, advance(chat))
	}
	return nil
}

// SweepAnnounced runs the announced sweeps one after another, so that they
// leave the store to a person's work in between.
func (m *Service) SweepAnnounced(ctx context.Context) error {
	for _, chat := range m.secretSweeps.announcedChats() {
		if err := ctx.Err(); err != nil {
			return err
		}
		m.sweepAnnounced(ctx, chat)
	}
	return nil
}

// RunAnnouncedSweeps runs sweeps as they are announced. A sweep that ctx
// interrupts stays owed in the store.
func (m *Service) RunAnnouncedSweeps(ctx context.Context) error {
	for {
		news := m.secretSweeps.nextAnnouncement()
		if err := m.SweepAnnounced(ctx); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-news:
		}
	}
}

func (m *Service) sweepAnnounced(ctx context.Context, rootSessionID string) {
	if revision, waiting := m.secretSweeps.announcement(rootSessionID); waiting {
		m.SweepSessionTree(ctx, rootSessionID, revision)
	}
}

// sweepBeforeShown finishes an announced sweep of the chat, whose stored text
// is not screened again where it is read.
func (m *Service) sweepBeforeShown(ctx context.Context, sessionID string) {
	if len(m.secretSweeps.announcedChats()) == 0 {
		return
	}
	if shown, err := m.sessionStore.Get(ctx, sessionID); err == nil {
		m.sweepAnnounced(context.WithoutCancel(ctx), shown.RootSessionID)
	}
}

// SweepSessionTree re-screens every declared stored copy of a session tree. It
// returns when the tree is swept, also where another call does it.
func (m *Service) SweepSessionTree(ctx context.Context, rootSessionID string, evidenceRevision uint64) {
	if m == nil || (m.transcriptStore == nil || m.storedText == nil || m.turnStore == nil || m.people == nil) || m.redactMessageForStorage == nil || rootSessionID == "" {
		return
	}
	running, claimed := m.secretSweeps.claim(rootSessionID, evidenceRevision)
	if !claimed {
		<-running
		return
	}
	for {
		m.sweepSessionTreeOnce(ctx, rootSessionID, evidenceRevision)
		next, more := m.secretSweeps.next(rootSessionID, evidenceRevision)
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
	rewritten, err := m.storedText.Sweep(ctx, storedtext.Chat{
		RootSessionID: rootSessionID, Generation: generation,
		Attribute: func(ctx context.Context, sessionID string) context.Context {
			return m.sweepContext(ctx, rootSessionID, sessionID)
		},
	})
	if err != nil {
		secretSweepLog.WarnContext(ctx, "secret sweep left rows unscreened",
			"root_session_id", observability.ShortSessionID(rootSessionID), "error", err)
	}
	if rewritten > 0 {
		secretSweepLog.InfoContext(ctx, "secret sweep rewrote stored rows",
			"root_session_id", observability.ShortSessionID(rootSessionID),
			"generation", generation, "rows", rewritten)
	}
}

// sweepContext adds the evidence scoped to one session of a tree.
func (m *Service) sweepContext(ctx context.Context, rootSessionID, sessionID string) context.Context {
	ctx = m.SecretContext(ctx, sessionID)
	if m.sweepEvidence == nil {
		return ctx
	}
	values, err := m.sweepEvidence(ctx, secretmatch.AskAttributionFrom(ctx).ProjectID, rootSessionID)
	if err != nil {
		// The durable matcher can still remove protected bytes without scoped references.
		secretSweepLog.WarnContext(ctx, "could not load scoped evidence for transcript sweep", "session_id", observability.ShortSessionID(sessionID), "error", err)
		return ctx
	}
	return secretmatch.WithScreeningValues(ctx, values)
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

// rescreenStoredMessage rewrites a row when current evidence changes it. A row
// written since msg was read has passed the same screen on its way in.
func (m *Service) rescreenStoredMessage(ctx context.Context, sessionID string, msg api.Message, generation uint64) (bool, error) {
	if _, changed := m.redactMessageForStorage(ctx, msg); !changed {
		return false, m.transcriptStore.StampMessageScreenGeneration(ctx, sessionID, msg.ID, generation)
	}
	screened, rewritten, err := m.transcriptStore.RescreenMessage(ctx, sessionID, msg.ID, func(stored *api.Message) (bool, error) {
		screened, changed := m.redactMessageForStorage(ctx, *stored)
		*stored = screened
		return changed, nil
	})
	if err != nil {
		return false, err
	}
	if err := m.transcriptStore.StampMessageScreenGeneration(ctx, sessionID, msg.ID, generation); err != nil {
		return rewritten, err
	}
	if rewritten {
		// Observers render from the row, so a silent rewrite would leave a value on
		// screen that the store no longer holds.
		m.PublishPatch(ctx, sessionID, screened)
	}
	return rewritten, nil
}
