package history

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type barrierCompactionStore struct {
	Compaction
	stageOnce    sync.Once
	stageEntered chan struct{}
	stageRelease chan struct{}
	stageResult  atomic.Int32 // 0=unset, 1=true, -1=false

	promoteOnce    sync.Once
	promoteEntered chan struct{}
	promoteRelease chan struct{}
	promoteResult  atomic.Int32 // 0=unset, 1=true, -1=false
}

func (b *barrierCompactionStore) StagePendingCompactionEnrichment(ctx context.Context, sessionID string, candidate store.PendingCompactionEnrichment) (bool, error) {
	if b.stageEntered != nil {
		b.stageOnce.Do(func() {
			close(b.stageEntered)
			<-b.stageRelease
		})
	}
	staged, err := b.Compaction.StagePendingCompactionEnrichment(ctx, sessionID, candidate)
	if staged {
		b.stageResult.Store(1)
	} else {
		b.stageResult.Store(-1)
	}
	return staged, err
}

func (b *barrierCompactionStore) PromotePendingCompactionEnrichment(ctx context.Context, sessionID string, expected store.PendingCompactionEnrichment) (bool, error) {
	if b.promoteEntered != nil {
		b.promoteOnce.Do(func() {
			close(b.promoteEntered)
			<-b.promoteRelease
		})
	}
	promoted, err := b.Compaction.PromotePendingCompactionEnrichment(ctx, sessionID, expected)
	if promoted {
		b.promoteResult.Store(1)
	} else {
		b.promoteResult.Store(-1)
	}
	return promoted, err
}

func seedHeldBaselineView(t *testing.T, h *durableHistoryHarness, rows int, label string, cfg compaction.CompactionConfig, holdPrefix bool) (*api.Session, []api.Message, *store.CompactionView) {
	t.Helper()
	sess, err := h.store.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	canonical := seedTurn(t, h.store, sess.ID, rows, label)
	last := canonical[len(canonical)-1]
	sources := make([]messageview.ContinuationSource, 0, len(canonical))
	for _, row := range canonical {
		sources = append(sources, messageview.ContinuationSource{
			MessageID:   row.ID,
			Ord:         row.Ord,
			Disposition: messageview.ContinuationSourceReference,
		})
	}
	text := strings.Repeat("Prior continuation content. ", 80)
	baseline := store.CompactionView{
		Generation:        1,
		CoveredThroughOrd: last.Ord,
		CoveredThroughID:  last.ID,
		SourceSeq:         last.Seq,
		Continuation: &messageview.Continuation{
			Format:     messageview.ContinuationFormat,
			Window:     cfg.ModelContextWindow,
			ThroughOrd: last.Ord,
			Sources:    sources,
			Reason:     messageview.ContinuationReasonReferencesOnly,
		},
		Messages: []api.Message{{
			ID:           "summary",
			Role:         api.MessageRoleAssistant,
			Content:      text,
			ContentParts: []api.MessageContentPart{{Content: text, Source: api.ContentSourceCompactionSummary}},
		}},
	}
	testutil.FailErr(t, "publish gen 1 baseline", h.store.Compaction.PutCompactionView(t.Context(), sess.ID, baseline))
	sess, err = h.store.Sessions.Get(t.Context(), sess.ID)
	testutil.FailErr(t, "reload session", err)
	if holdPrefix {
		_, err = h.svc.Load(t.Context(), sess)
		testutil.FailErr(t, "load to hold prefix", err)
		_ = h.svc.enrichment.claimDiscretionary(sess.ID, "prior-episode")
	}
	view, ok, err := h.store.Compaction.GetCompactionView(t.Context(), sess.ID)
	testutil.FailErr(t, "read gen 1 baseline", err)
	if !ok {
		t.Fatal("missing gen 1 baseline")
	}
	return sess, canonical, view
}

func seedRaceSession(t *testing.T, cfg compaction.CompactionConfig) (*durableHistoryHarness, *api.Session, []api.Message, *store.CompactionView) {
	t.Helper()
	dir := t.TempDir()
	h := openDurableHistoryHarness(t, dir, filepath.Join(dir, "race.db"), t.TempDir(), cfg, true)
	t.Cleanup(func() { h.close(t) })
	sess, canonical, view := seedHeldBaselineView(t, h, 6, "competing writer observation", cfg, true)
	return h, sess, canonical, view
}

func makeCompetingGen2(view1 *store.CompactionView, label string) store.CompactionView {
	cont := messageview.CloneContinuation(view1.Continuation)
	cont.SummaryThroughOrd = view1.Continuation.ThroughOrd
	cont.Reason = messageview.ContinuationReasonSummarized
	cont.Summary.Facts = []messageview.ContinuationSummaryItem{{
		Text:     label,
		PageID:   42,
		StartOrd: 1,
		EndOrd:   view1.Continuation.ThroughOrd,
	}}
	v := *view1
	v.Generation = view1.Generation + 1
	v.Continuation = cont
	return v
}

func runStageBoundaryCompetingOrder(t *testing.T, cfg compaction.CompactionConfig, secondWriterFirst bool) {
	h, sess, canonical, view1 := seedRaceSession(t, cfg)
	barrier := &barrierCompactionStore{
		Compaction:   h.store.Compaction,
		stageEntered: make(chan struct{}),
		stageRelease: make(chan struct{}),
	}
	h.svc.compactionStore = barrier

	token, err := h.svc.Gate.Capture(t.Context(), sess.ID)
	testutil.FailErr(t, "capture turn token", err)
	sc := compaction.NewSimpleCompactor(cfg, newCountingFixtureSummarizer("Delayed writer A fact"))
	doneA := make(chan struct{})
	go func() {
		defer close(doneA)
		h.svc.continuationEnricher().run(t.Context(), token, sc, compaction.SessionInfo{ID: sess.ID}, canonical, *view1)
	}()
	select {
	case <-barrier.stageEntered:
	case <-doneA:
		t.Fatal("writer A exited before reaching StagePendingCompactionEnrichment boundary")
	}

	if secondWriterFirst {
		competing := makeCompetingGen2(view1, "Competing writer B gen 2 fact")
		testutil.FailErr(t, "writer B advance generation", h.store.Compaction.PutCompactionView(t.Context(), sess.ID, competing))
		close(barrier.stageRelease)
		<-doneA
		if barrier.stageResult.Load() != -1 {
			t.Fatalf("delayed stale writer A should have been rejected at store boundary, result=%d", barrier.stageResult.Load())
		}
		finalView, ok, err := h.store.Compaction.GetCompactionView(t.Context(), sess.ID)
		testutil.FailErr(t, "read final view", err)
		if !ok || finalView.Generation != 2 || len(finalView.Continuation.Summary.Facts) != 1 ||
			finalView.Continuation.Summary.Facts[0].Text != "Competing writer B gen 2 fact" {
			t.Fatalf("stale writer A corrupted competing gen 2 view: %+v", finalView)
		}
		if _, staged, err := h.store.Compaction.GetPendingCompactionEnrichment(t.Context(), sess.ID); err != nil || staged {
			t.Fatalf("stale pending stage remained after gen 2: staged=%v err=%v", staged, err)
		}
		return
	}

	close(barrier.stageRelease)
	<-doneA
	if barrier.stageResult.Load() != 1 {
		t.Fatalf("writer A should have staged on gen 1, result=%d", barrier.stageResult.Load())
	}
	if pending, staged, err := h.store.Compaction.GetPendingCompactionEnrichment(t.Context(), sess.ID); err != nil || !staged || pending.SourceGeneration != 1 {
		t.Fatalf("expected gen 1 pending stage after writer A, got staged=%v pending=%+v err=%v", staged, pending, err)
	}
	competing := makeCompetingGen2(view1, "Writer B subsequent gen 2 fact")
	testutil.FailErr(t, "writer B advance generation after stage", h.store.Compaction.PutCompactionView(t.Context(), sess.ID, competing))
	if _, staged, err := h.store.Compaction.GetPendingCompactionEnrichment(t.Context(), sess.ID); err != nil || staged {
		t.Fatalf("writer B gen 2 did not clear superseded gen 1 stage: staged=%v err=%v", staged, err)
	}
	finalView, ok, err := h.store.Compaction.GetCompactionView(t.Context(), sess.ID)
	testutil.FailErr(t, "read final view", err)
	if !ok || finalView.Generation != 2 || finalView.Continuation.Summary.Facts[0].Text != "Writer B subsequent gen 2 fact" {
		t.Fatalf("unexpected final view after ordered release: %+v", finalView)
	}
}

func runPromoteBoundaryCompetingOrder(t *testing.T, cfg compaction.CompactionConfig, secondWriterFirst bool) {
	h, sess, canonical, view1 := seedRaceSession(t, cfg)
	enriched := messageview.CloneContinuation(view1.Continuation)
	enriched.SummaryThroughOrd = canonical[len(canonical)-1].Ord
	enriched.Reason = messageview.ContinuationReasonSummarized
	enriched.Summary.Facts = []messageview.ContinuationSummaryItem{{
		Text:     "Staged promoter fact",
		PageID:   7,
		StartOrd: canonical[0].Ord,
		EndOrd:   enriched.SummaryThroughOrd,
	}}
	testutil.FailErr(t, "stage candidate", publishTestSynthesis(t.Context(), h.svc, compaction.SessionInfo{ID: sess.ID}, *view1, enriched))

	barrier := &barrierCompactionStore{
		Compaction:     h.store.Compaction,
		promoteEntered: make(chan struct{}),
		promoteRelease: make(chan struct{}),
	}
	adopter := &Service{
		sessionStore:    h.store.Sessions,
		transcriptStore: h.store.Transcript,
		compactionStore: barrier,
		recallAvailable: func(context.Context, *api.Session) bool { return true },
	}
	adopterSess, err := h.store.Sessions.Get(t.Context(), sess.ID)
	testutil.FailErr(t, "get adopter session", err)

	adoptErr := make(chan error, 1)
	go func() {
		_, lerr := adopter.Load(t.Context(), adopterSess)
		adoptErr <- lerr
	}()
	select {
	case <-barrier.promoteEntered:
	case lerr := <-adoptErr:
		t.Fatalf("adopter exited before promote boundary: err=%v", lerr)
	}

	competing := makeCompetingGen2(view1, "Competing put gen 2 fact")
	if secondWriterFirst {
		testutil.FailErr(t, "competing gen 2 before promote", h.store.Compaction.PutCompactionView(t.Context(), sess.ID, competing))
		close(barrier.promoteRelease)
		testutil.FailErr(t, "adopter load after competing gen 2", <-adoptErr)
		if barrier.promoteResult.Load() != -1 {
			t.Fatalf("stale promote succeeded after competing gen 2")
		}
		finalView, ok, err := h.store.Compaction.GetCompactionView(t.Context(), sess.ID)
		testutil.FailErr(t, "read final view", err)
		if !ok || finalView.Generation != 2 || finalView.Continuation.Summary.Facts[0].Text != "Competing put gen 2 fact" {
			t.Fatalf("stale promote overwrote competing gen 2: %+v", finalView)
		}
		return
	}

	close(barrier.promoteRelease)
	testutil.FailErr(t, "adopter load promote first", <-adoptErr)
	if barrier.promoteResult.Load() != 1 {
		t.Fatalf("expected adopter promote to succeed first")
	}
	if putErr := h.store.Compaction.PutCompactionView(t.Context(), sess.ID, competing); putErr == nil {
		t.Fatal("stale competing PutCompactionView for gen 2 succeeded after promote already published gen 2")
	}
	finalView, ok, err := h.store.Compaction.GetCompactionView(t.Context(), sess.ID)
	testutil.FailErr(t, "read final view", err)
	if !ok || finalView.Generation != 2 || finalView.Continuation.Summary.Facts[0].Text != "Staged promoter fact" {
		t.Fatalf("stale competing put overwrote promoted gen 2: %+v", finalView)
	}
}

// TestCompactionCompetingWritersAtStoreBoundaryBothOrders delays a writer at
// the existing store boundary while a second writer advances the generation,
// releasing in both valid orders under race detection.
func TestCompactionCompetingWritersAtStoreBoundaryBothOrders(t *testing.T) {
	cfg := compaction.DefaultCompactionConfig()
	t.Run("stage_boundary_second_writer_wins_first", func(t *testing.T) {
		runStageBoundaryCompetingOrder(t, cfg, true)
	})
	t.Run("stage_boundary_delayed_writer_commits_first", func(t *testing.T) {
		runStageBoundaryCompetingOrder(t, cfg, false)
	})
	t.Run("promote_boundary_competing_put_first", func(t *testing.T) {
		runPromoteBoundaryCompetingOrder(t, cfg, true)
	})
	t.Run("promote_boundary_promote_first", func(t *testing.T) {
		runPromoteBoundaryCompetingOrder(t, cfg, false)
	})
}

// TestCompactionInvalidPendingDataCannotReplaceOrBlockRecovery inserts corrupt
// and stale pending rows through existing store facilities and verifies that
// neither can replace a newer view or fabricate progress, while valid recovery
// proceeds cleanly.
func TestCompactionInvalidPendingDataCannotReplaceOrBlockRecovery(t *testing.T) {
	cfg := compaction.DefaultCompactionConfig()
	dir := t.TempDir()
	h := openDurableHistoryHarness(t, dir, filepath.Join(dir, "invalid.db"), t.TempDir(), cfg, true)
	defer h.close(t)

	sess, canonical, _ := seedHeldBaselineView(t, h, 4, "invalid pending test observation", cfg, false)
	last := canonical[len(canonical)-1]

	// 1. Seed corrupt pending payload through SQLite store table.
	_, err := h.sqlDB.ExecContext(t.Context(), `INSERT INTO pending_compaction_enrichments
		(session_id, source_generation, episode_id, chunk_revision, covered_through_ord, covered_through_message_id, source_seq, view_json, tokens_before, tokens_after, created_at)
		VALUES (?, 1, 'ep:1:corrupt', 50, ?, ?, ?, '{"format":99,"messages":[]}', 100, 50, '2026-01-01T00:00:00Z')`,
		sess.ID, last.Ord, last.ID, last.Seq)
	testutil.FailErr(t, "insert corrupt pending row", err)

	pending, ok, err := h.store.Compaction.GetPendingCompactionEnrichment(t.Context(), sess.ID)
	testutil.FailErr(t, "read corrupt pending row", err)
	if !ok || pending == nil || !pending.Corrupt {
		t.Fatalf("expected corrupt pending row to be flagged, got ok=%v pending=%+v", ok, pending)
	}

	// Reopen and cold-open Load must discard corrupt pending row without advancing generation.
	h = h.reopen(t)
	reloadedSess, err := h.store.Sessions.Get(t.Context(), sess.ID)
	testutil.FailErr(t, "reload session after corrupt pending", err)
	_, err = h.svc.Load(t.Context(), reloadedSess)
	testutil.FailErr(t, "cold open load with corrupt pending", err)
	if reloadedSess.CompactionGeneration != 1 {
		t.Fatalf("corrupt pending advanced generation to %d, want 1", reloadedSess.CompactionGeneration)
	}
	if _, stillExists, err := h.store.Compaction.GetPendingCompactionEnrichment(t.Context(), sess.ID); err != nil || stillExists {
		t.Fatalf("corrupt pending row not discarded on cold open: exists=%v err=%v", stillExists, err)
	}

	// 2. Seed corrupt pending row again (valid JSON with invalid continuation
	// format, matching the SQLite json_valid check) and verify background
	// continueSynthesis ignores it, synthesizes cleanly from active view, and replaces it.
	_, err = h.sqlDB.ExecContext(t.Context(), `INSERT INTO pending_compaction_enrichments
		(session_id, source_generation, episode_id, chunk_revision, covered_through_ord, covered_through_message_id, source_seq, view_json, tokens_before, tokens_after, created_at)
		VALUES (?, 1, 'ep:1:corrupt2', 99, ?, ?, ?, '{"format":1,"continuation":{"format":99},"messages":[]}', 100, 50, '2026-01-01T00:00:00Z')`,
		sess.ID, last.Ord, last.ID, last.Seq)
	testutil.FailErr(t, "insert second corrupt pending row", err)

	runPassAndWait(t, h.svc, sess.ID)
	if h.summarizer.synthCalls() == 0 {
		t.Fatal("background synthesis was blocked by corrupt pending row")
	}
	outcome := capturePublicOutcome(t, h, sess.ID, cfg)
	if outcome.generation != 2 || outcome.reason != messageview.ContinuationReasonSummarized || outcome.summaryThroughOrd != last.Ord {
		t.Fatalf("recovery after corrupt pending did not converge: %+v", outcome)
	}

	// 3. Seed a stale-generation (gen 1) pending row while active view is already gen 2.
	_, err = h.sqlDB.ExecContext(t.Context(), `INSERT INTO pending_compaction_enrichments
		(session_id, source_generation, episode_id, chunk_revision, covered_through_ord, covered_through_message_id, source_seq, view_json, tokens_before, tokens_after, created_at)
		VALUES (?, 1, 'ep:1:stale', 120, ?, ?, ?, '{"format":1,"messages":[]}', 100, 50, '2026-01-01T00:00:00Z')`,
		sess.ID, last.Ord, last.ID, last.Seq)
	testutil.FailErr(t, "insert stale-gen pending row", err)

	h = h.reopen(t)
	h.summarizer.resetCounts()
	reloadedGen2, err := h.store.Sessions.Get(t.Context(), sess.ID)
	testutil.FailErr(t, "reload gen 2 session", err)
	_, err = h.svc.Load(t.Context(), reloadedGen2)
	testutil.FailErr(t, "cold open load with stale-gen pending", err)
	if reloadedGen2.CompactionGeneration != 2 {
		t.Fatalf("stale pending altered gen 2 session to %d", reloadedGen2.CompactionGeneration)
	}
	if _, stillExists, err := h.store.Compaction.GetPendingCompactionEnrichment(t.Context(), sess.ID); err != nil || stillExists {
		t.Fatalf("stale-gen pending row not discarded on cold open: exists=%v err=%v", stillExists, err)
	}
	runPassAndWait(t, h.svc, sess.ID)
	if h.summarizer.synthCalls() != 0 {
		t.Fatalf("settled gen 2 spent %d unexpected calls after stale pending discard", h.summarizer.synthCalls())
	}
}

func assertPendingReadErrorsAbortWithoutDuplicateSynthesis(t *testing.T, h *durableHistoryHarness, sess *api.Session, canonical []api.Message, baseView *store.CompactionView) {
	t.Helper()
	last := canonical[len(canonical)-1]
	pendingReadErr := errors.New("injected pending enrichment read failure")
	h.svc.compactionStore = &failingGetPendingCompaction{Compaction: h.store.Compaction, getErr: pendingReadErr}
	defer func() { h.svc.compactionStore = h.store.Compaction }()
	h.summarizer.resetCounts()
	runPassAndWait(t, h.svc, sess.ID)
	if h.summarizer.synthCalls() != 0 {
		t.Fatalf("pending read error triggered %d duplicate synthesis calls, want 0", h.summarizer.synthCalls())
	}
	if _, ferr := h.svc.ForceCompact(t.Context(), sess.ID); !errors.Is(ferr, pendingReadErr) {
		t.Fatalf("ForceCompact error = %v, want %v", ferr, pendingReadErr)
	}
	if werr := h.svc.writeCompactionView(t.Context(), sess, canonical, compaction.ContextMessagesFromAPI(baseView.Messages), compaction.CompactionReport{}, last.Ord, last.ID, last.Seq); !errors.Is(werr, pendingReadErr) {
		t.Fatalf("writeCompactionView error = %v, want %v", werr, pendingReadErr)
	}
	if _, stillStaged, err := h.store.Compaction.GetPendingCompactionEnrichment(t.Context(), sess.ID); err != nil || !stillStaged {
		t.Fatalf("pending read error cleared staged row: staged=%v err=%v", stillStaged, err)
	}
}

func assertNilReportCarryGuards(t *testing.T, h *durableHistoryHarness, sess *api.Session, canonical []api.Message, baseView *store.CompactionView, stagedCont *messageview.Continuation, stagedSummaryText string) {
	t.Helper()
	last := canonical[len(canonical)-1]
	// Missing summary part must not match for adoption.
	staged, err := h.store.Compaction.StagePendingCompactionEnrichment(t.Context(), sess.ID, store.PendingCompactionEnrichment{
		SourceGeneration: 1, EpisodeID: compactionEpisodeID(1, last.Ord, last.ID, last.Seq), ChunkRevision: 2,
		CoveredThroughOrd: last.Ord, CoveredThroughID: last.ID, SourceSeq: last.Seq, Continuation: stagedCont,
		Messages: []api.Message{{ID: "plain", Role: api.MessageRoleAssistant, Content: "not a summary part"}},
	})
	testutil.FailErr(t, "stage pending without summary part", err)
	if !staged {
		t.Fatal("expected pending without summary part to stage")
	}
	reader := compactionReader{transcript: h.svc.transcriptStore, compaction: h.svc.compactionStore}
	if _, matched, err := reader.matchingPendingEnrichment(t.Context(), sess.ID, baseView); err != nil || matched {
		t.Fatalf("pending without summary part must not match for adoption: matched=%v err=%v", matched, err)
	}

	// Oversized pending summary must be rejected by ProjectionDoesNotGrow.
	oversizedSummary := strings.Repeat("Oversized pending summary growth. ", 160)
	staged, err = h.store.Compaction.StagePendingCompactionEnrichment(t.Context(), sess.ID, store.PendingCompactionEnrichment{
		SourceGeneration: 1, EpisodeID: compactionEpisodeID(1, last.Ord, last.ID, last.Seq), ChunkRevision: 3,
		CoveredThroughOrd: last.Ord, CoveredThroughID: last.ID, SourceSeq: last.Seq, Continuation: stagedCont,
		Messages: []api.Message{{ID: "summary", Role: api.MessageRoleAssistant, Content: oversizedSummary,
			ContentParts: []api.MessageContentPart{{Content: oversizedSummary, Source: api.ContentSourceCompactionSummary}}}},
	})
	testutil.FailErr(t, "stage oversized pending", err)
	if !staged {
		t.Fatal("expected oversized pending to stage")
	}
	testutil.FailErr(t, "write nil-report view with oversized pending", h.svc.writeCompactionView(
		t.Context(), sess, canonical, compaction.ContextMessagesFromAPI(baseView.Messages),
		compaction.CompactionReport{TokensAfter: compaction.EstimateMessagesTokens(compaction.ContextMessagesFromAPI(baseView.Messages))},
		last.Ord, last.ID, last.Seq,
	))
	afterOversized, ok, err := h.store.Compaction.GetCompactionView(t.Context(), sess.ID)
	testutil.FailErr(t, "read view after oversized pending", err)
	if !ok || afterOversized.Generation != 2 || afterOversized.Messages[0].Content != baseView.Messages[0].Content ||
		afterOversized.Continuation.SummaryThroughOrd != baseView.Continuation.SummaryThroughOrd {
		t.Fatalf("oversized pending bypassed growth budget: %+v", afterOversized)
	}

	// Changed destination summary slot must be protected from replacement.
	sess, err = h.store.Sessions.Get(t.Context(), sess.ID)
	testutil.FailErr(t, "reload gen 2 session", err)
	stagedGen2 := messageview.CloneContinuation(afterOversized.Continuation)
	stagedGen2.SummaryThroughOrd = canonical[1].Ord
	stagedGen2.Summary.Facts = []messageview.ContinuationSummaryItem{{Text: "Gen 2 staged fact", PageID: 2, StartOrd: canonical[0].Ord, EndOrd: canonical[1].Ord}}
	staged, err = h.store.Compaction.StagePendingCompactionEnrichment(t.Context(), sess.ID, store.PendingCompactionEnrichment{
		SourceGeneration: 2, EpisodeID: compactionEpisodeID(2, last.Ord, last.ID, last.Seq), ChunkRevision: 4,
		CoveredThroughOrd: last.Ord, CoveredThroughID: last.ID, SourceSeq: last.Seq, Continuation: stagedGen2,
		Messages: []api.Message{{ID: "summary", Role: api.MessageRoleAssistant, Content: stagedSummaryText,
			ContentParts: []api.MessageContentPart{{Content: stagedSummaryText, Source: api.ContentSourceCompactionSummary}}}},
	})
	testutil.FailErr(t, "stage gen 2 pending", err)
	if !staged {
		t.Fatal("expected gen 2 pending to stage")
	}
	changedSummaryText := "CHANGED_DESTINATION_SUMMARY"
	changedMsgs := []compaction.ContextMessage{{
		ID: "summary", Role: string(api.MessageRoleAssistant), Content: changedSummaryText,
		ContentParts: []api.MessageContentPart{{Content: changedSummaryText, Source: api.ContentSourceCompactionSummary}},
	}}
	testutil.FailErr(t, "write nil-report view with changed summary slot", h.svc.writeCompactionView(
		t.Context(), sess, canonical, changedMsgs, compaction.CompactionReport{}, last.Ord, last.ID, last.Seq,
	))
	afterChanged, ok, err := h.store.Compaction.GetCompactionView(t.Context(), sess.ID)
	testutil.FailErr(t, "read view after changed summary slot", err)
	if !ok || afterChanged.Generation != 3 || afterChanged.Messages[0].Content != changedSummaryText ||
		afterChanged.Continuation.SummaryThroughOrd != afterOversized.Continuation.SummaryThroughOrd {
		t.Fatalf("pending summary overwrote changed destination summary slot: %+v", afterChanged)
	}
}

// TestCompactionPendingReadErrorAndMismatchedSummarySafety verifies pending
// read error propagation, nil-report carry guards, and newer-content protection.
func TestCompactionPendingReadErrorAndMismatchedSummarySafety(t *testing.T) {
	cfg := compaction.DefaultCompactionConfig()
	dir := t.TempDir()
	h := openDurableHistoryHarness(t, dir, filepath.Join(dir, "safety.db"), t.TempDir(), cfg, true)
	defer h.close(t)

	sess, canonical, baseView := seedHeldBaselineView(t, h, 4, "safety observation", cfg, false)
	last := canonical[len(canonical)-1]

	stagedCont := messageview.CloneContinuation(baseView.Continuation)
	stagedCont.SummaryThroughOrd = canonical[1].Ord
	stagedCont.Summary.Facts = []messageview.ContinuationSummaryItem{{
		Text: "Staged summary fact", PageID: 1, StartOrd: canonical[0].Ord, EndOrd: canonical[1].Ord,
	}}
	stagedSummaryText := "STAGED_RENDERED_SUMMARY"
	staged, err := h.store.Compaction.StagePendingCompactionEnrichment(t.Context(), sess.ID, store.PendingCompactionEnrichment{
		SourceGeneration: 1, EpisodeID: compactionEpisodeID(1, last.Ord, last.ID, last.Seq), ChunkRevision: 1,
		CoveredThroughOrd: last.Ord, CoveredThroughID: last.ID, SourceSeq: last.Seq, Continuation: stagedCont,
		Messages: []api.Message{{ID: "summary", Role: api.MessageRoleAssistant, Content: stagedSummaryText,
			ContentParts: []api.MessageContentPart{{Content: stagedSummaryText, Source: api.ContentSourceCompactionSummary}}}},
	})
	testutil.FailErr(t, "stage valid pending", err)
	if !staged {
		t.Fatal("expected valid pending to stage")
	}

	assertPendingReadErrorsAbortWithoutDuplicateSynthesis(t, h, sess, canonical, baseView)
	assertNilReportCarryGuards(t, h, sess, canonical, baseView, stagedCont, stagedSummaryText)

	// Newer continuation produced by writeCompactionView must never be overwritten.
	sess, err = h.store.Sessions.Get(t.Context(), sess.ID)
	testutil.FailErr(t, "reload gen 3 session", err)
	newerCont := messageview.CloneContinuation(baseView.Continuation)
	newerCont.SummaryThroughOrd = last.Ord
	newerCont.Reason = messageview.ContinuationReasonSummarized
	newerCont.Summary.Facts = []messageview.ContinuationSummaryItem{{Text: "Newer compaction fact", PageID: 9, StartOrd: canonical[0].Ord, EndOrd: last.Ord}}
	newerSummaryText := "NEWER_COMPACTION_SUMMARY"
	newerMsgs := []compaction.ContextMessage{{
		ID: "summary", Role: string(api.MessageRoleAssistant), Content: newerSummaryText,
		ContentParts: []api.MessageContentPart{{Content: newerSummaryText, Source: api.ContentSourceCompactionSummary}},
	}}
	testutil.FailErr(t, "write newer continuation view", h.svc.writeCompactionView(
		t.Context(), sess, canonical, newerMsgs,
		compaction.CompactionReport{SessionCompacted: true, Continuation: newerCont},
		last.Ord, last.ID, last.Seq,
	))
	published, ok, err := h.store.Compaction.GetCompactionView(t.Context(), sess.ID)
	testutil.FailErr(t, "read published newer view", err)
	if !ok || published.Generation != 4 || published.Continuation == nil ||
		published.Continuation.SummaryThroughOrd != last.Ord || published.Messages[0].Content != newerSummaryText {
		t.Fatalf("staged pending overwrote newer compaction content: %+v", published)
	}
}

// TestForceCompactPreservesCoverageAcrossCoveredPasses verifies repeated
// ForceCompact on an already-covered session preserves CoveredThroughOrd and
// keeps Load->ApplyView and Project strictly ordered without duplicate rows.
func TestForceCompactPreservesCoverageAcrossCoveredPasses(t *testing.T) {
	cfg := compaction.DefaultCompactionConfig()
	dir := t.TempDir()
	h := openDurableHistoryHarness(t, dir, filepath.Join(dir, "force-covered.db"), t.TempDir(), cfg, true)
	defer h.close(t)

	sess, canonical := seedMultiPassCompactionSession(t, h, 100)
	wantLast := canonical[len(canonical)-1]
	wantCovered := wantLast.Ord
	buildMultiPassReferencesBaseline(t, h, sess.ID, 140)

	view, ok, err := h.store.Compaction.GetCompactionView(t.Context(), sess.ID)
	testutil.FailErr(t, "read view after multi-pass ForceCompact", err)
	if !ok || view == nil {
		t.Fatalf("missing compaction view after multi-pass ForceCompact: ok=%v", ok)
	}
	if view.CoveredThroughOrd != wantCovered ||
		view.CoveredThroughID != wantLast.ID || view.SourceSeq != wantLast.Seq {
		t.Fatalf("covered boundary = (ord=%d id=%q seq=%d), want (ord=%d id=%q seq=%d)",
			view.CoveredThroughOrd, view.CoveredThroughID, view.SourceSeq, wantCovered, wantLast.ID, wantLast.Seq)
	}
	openerCount := 0
	for _, msg := range view.Messages {
		if msg.ID == canonical[0].ID {
			openerCount++
		}
	}
	if openerCount > 1 {
		t.Fatalf("opener %q duplicated %d times in view.Messages", canonical[0].ID, openerCount)
	}

	reloaded, err := h.store.Sessions.Get(t.Context(), sess.ID)
	testutil.FailErr(t, "reload session", err)
	loaded, err := h.svc.Load(t.Context(), reloaded)
	testutil.FailErr(t, "load after ForceCompact", err)
	applied := h.svc.ApplyView(t.Context(), reloaded, loaded)
	projected, err := h.svc.Project(t.Context(), reloaded)
	testutil.FailErr(t, "project after ForceCompact", err)

	appliedIDs, appliedOrds := assertOrderedPromptProjection(t, "ForceCompact Load->ApplyView", applied)
	projIDs, projOrds := assertOrderedPromptProjection(t, "ForceCompact Project", projected)
	if !slices.Equal(appliedIDs, projIDs) || !slices.Equal(appliedOrds, projOrds) {
		t.Fatalf("ForceCompact Load->ApplyView vs Project mismatch:\n applied=%v (%v)\n project=%v (%v)",
			appliedIDs, appliedOrds, projIDs, projOrds)
	}

	// Deliberate hold controls: an unsettled live draft or unanswered in-flight
	// tool call after a covered view must hold ForceCompact instead of bypassing
	// the loader to publish a new generation over the raw prior boundary.
	genBeforeHold := view.Generation
	testutil.FailErr(t, "append unsettled live draft", h.store.Transcript.AppendMessages(t.Context(), sess.ID, api.Message{
		ID:          "unsettled-live-draft",
		Role:        api.MessageRoleAssistant,
		DraftStatus: api.DraftStatusLive,
		Content:     "in-flight draft " + strings.Repeat("token ", 600),
	}))
	if _, err := h.svc.ForceCompact(t.Context(), sess.ID); err != nil {
		t.Fatalf("ForceCompact with unsettled draft: %v", err)
	}
	afterDraft, ok, err := h.store.Compaction.GetCompactionView(t.Context(), sess.ID)
	testutil.FailErr(t, "read view after unsettled draft ForceCompact", err)
	if !ok || afterDraft.Generation != genBeforeHold || afterDraft.CoveredThroughOrd != wantCovered {
		t.Fatalf("ForceCompact bypassed unsettled draft hold: gen=%d covered=%d, want gen=%d covered=%d",
			afterDraft.Generation, afterDraft.CoveredThroughOrd, genBeforeHold, wantCovered)
	}

	testutil.FailErr(t, "append unanswered in-flight tool call", h.store.Transcript.AppendMessages(t.Context(), sess.ID, api.Message{
		ID:        "inflight-call-asst",
		Role:      api.MessageRoleAssistant,
		Content:   "calling tool",
		ToolCalls: []api.ToolCall{{ID: "inflight-call-1", Name: "command", Args: map[string]any{"command": "pwd"}}},
	}))
	if _, err := h.svc.ForceCompact(t.Context(), sess.ID); err != nil {
		t.Fatalf("ForceCompact with in-flight tool call: %v", err)
	}
	afterInFlight, ok, err := h.store.Compaction.GetCompactionView(t.Context(), sess.ID)
	testutil.FailErr(t, "read view after in-flight tool call ForceCompact", err)
	if !ok || afterInFlight.Generation != genBeforeHold || afterInFlight.CoveredThroughOrd != wantCovered {
		t.Fatalf("ForceCompact bypassed in-flight tool call hold: gen=%d covered=%d, want gen=%d covered=%d",
			afterInFlight.Generation, afterInFlight.CoveredThroughOrd, genBeforeHold, wantCovered)
	}
}
