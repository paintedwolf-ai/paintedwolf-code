package history

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/limits/limitstest"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/pkg/api"
)

func seedEnrichmentFixture(t *testing.T, cfg compaction.CompactionConfig) (*Service, *store.Repositories, *api.Session, []api.Message) {
	t.Helper()
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	svc, sqlStore, sess := stableTurnSession(t, cfg)
	canonical := seedTurn(t, sqlStore, sess.ID, 6, "recorded observation")
	last := canonical[len(canonical)-1]
	text := strings.Repeat("Prior continuation content. ", 80)
	sources := make([]messageview.ContinuationSource, 0, len(canonical))
	for _, row := range canonical {
		sources = append(sources, messageview.ContinuationSource{
			MessageID:   row.ID,
			Ord:         row.Ord,
			Disposition: messageview.ContinuationSourceReference,
		})
	}
	record := &messageview.Continuation{
		Format:     messageview.ContinuationFormat,
		Window:     requireHistoryBudget(t, svc, sess).ModelContextWindow,
		ThroughOrd: last.Ord,
		Sources:    sources,
		Reason:     messageview.ContinuationReasonReferencesOnly,
		// Only a record with a finding is worth holding its prefix for.
		Summary: messageview.ContinuationSummary{Facts: []messageview.ContinuationSummaryItem{{Text: "earlier fact", StartOrd: canonical[0].Ord, EndOrd: canonical[0].Ord}}},
	}
	testutil.FailErr(t, "publish baseline", sqlStore.Compaction.PutCompactionView(t.Context(), sess.ID, store.CompactionView{
		Generation:        1,
		CoveredThroughOrd: last.Ord,
		CoveredThroughID:  last.ID,
		SourceSeq:         last.Seq,
		Continuation:      record,
		Messages: []api.Message{{
			ID:           "summary",
			Role:         api.MessageRoleAssistant,
			Content:      text,
			ContentParts: []api.MessageContentPart{{Content: text, Source: "compaction_summary"}},
		}},
	}))
	sess, err := sqlStore.Sessions.Get(t.Context(), sess.ID)
	testutil.FailErr(t, "reload session", err)
	return svc, sqlStore, sess, canonical
}

// TestPendingEnrichmentDiscretionaryOnceAndOverlappingEpisodes verifies that
// an active rendered prefix allows at most one discretionary adoption per
// episode without an intervening required break; subsequent enrichment or an
// overlapping episode stays staged durably without churning the active view.
func TestPendingEnrichmentDiscretionaryOnceAndOverlappingEpisodes(t *testing.T) {
	ctx := t.Context()
	cfg := compaction.DefaultCompactionConfig()
	svc, sqlStore, sess, canonical := seedEnrichmentFixture(t, cfg)

	// Establish an active rendered prefix in cutoffs.
	_, err := svc.Load(ctx, sess)
	testutil.FailErr(t, "initial load", err)
	if !svc.cutoffs.hasSession(sess.ID) {
		t.Fatal("expected active rendered prefix after Load")
	}

	view1, ok, err := sqlStore.Compaction.GetCompactionView(ctx, sess.ID)
	testutil.FailErr(t, "get baseline view", err)
	if !ok {
		t.Fatal("baseline view missing")
	}

	// First enrichment on gen 1: spends the single discretionary adoption.
	enriched1 := messageview.CloneContinuation(view1.Continuation)
	enriched1.SummaryThroughOrd = canonical[2].Ord
	enriched1.Summary.Facts = []messageview.ContinuationSummaryItem{{Text: "episode 1 fact", StartOrd: canonical[0].Ord, EndOrd: canonical[2].Ord}}
	promoted1, err := publishTestSynthesisOutcome(ctx, svc, compaction.SessionInfo{ID: sess.ID}, *view1, enriched1)
	testutil.FailErr(t, "publish first enrichment", err)
	if !promoted1 {
		t.Fatal("first discretionary enrichment reported promoted=false, want true")
	}

	var logBuf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })
	logSynthesisOutcome(ctx, sess.ID, view1.Generation, synthesisSource{}, 1, promoted1, nil)
	if !strings.Contains(logBuf.String(), "outcome=published") {
		t.Fatalf("promoted enrichment logged %q, want outcome=published", logBuf.String())
	}

	after1, ok, err := sqlStore.Compaction.GetCompactionView(ctx, sess.ID)
	testutil.FailErr(t, "get view after discretionary adoption", err)
	if !ok || after1.Generation != view1.Generation+1 {
		t.Fatalf("generation after first discretionary adoption = %d, want %d", after1.Generation, view1.Generation+1)
	}

	// Second enrichment (overlapping/further chunk revision) with no intervening
	// required break: must stage durably without churning the active view!
	enriched2 := messageview.CloneContinuation(after1.Continuation)
	enriched2.SummaryThroughOrd = canonical[len(canonical)-1].Ord
	enriched2.Summary.Facts = []messageview.ContinuationSummaryItem{enriched1.Summary.Facts[0], {Text: "episode 2 fact", StartOrd: canonical[3].Ord, EndOrd: enriched2.SummaryThroughOrd}}
	promoted2, err := publishTestSynthesisOutcome(ctx, svc, compaction.SessionInfo{ID: sess.ID}, *after1, enriched2)
	testutil.FailErr(t, "stage second enrichment", err)
	if promoted2 {
		t.Fatal("second enrichment reported promoted=true while held behind active prefix")
	}
	logBuf.Reset()
	logSynthesisOutcome(ctx, sess.ID, after1.Generation, synthesisSource{}, 1, promoted2, nil)
	if !strings.Contains(logBuf.String(), "outcome=staged") || strings.Contains(logBuf.String(), "outcome=published") {
		t.Fatalf("staged-only enrichment logged %q, want outcome=staged", logBuf.String())
	}

	still, ok, err := sqlStore.Compaction.GetCompactionView(ctx, sess.ID)
	testutil.FailErr(t, "get active view while second enrichment staged", err)
	if !ok || still.Generation != after1.Generation {
		t.Fatalf("active generation churned to %d, want held at %d", still.Generation, after1.Generation)
	}
	pending, hasPending, err := sqlStore.Compaction.GetPendingCompactionEnrichment(ctx, sess.ID)
	testutil.FailErr(t, "get staged enrichment", err)
	if !hasPending || pending == nil || pending.SourceGeneration != after1.Generation || pending.ChunkRevision <= 0 {
		t.Fatalf("unexpected staged enrichment: ok=%v pending=%+v", hasPending, pending)
	}

	// Pure append within budget keeps the active view and pending staged.
	testutil.FailErr(t, "append within budget", sqlStore.Transcript.AppendMessages(ctx, sess.ID, turnExchange(900, "short")...))
	_, err = svc.Load(ctx, sess)
	testutil.FailErr(t, "load after small append", err)
	if sess.CompactionGeneration != after1.Generation {
		t.Fatalf("generation changed on pure append within budget: %d", sess.CompactionGeneration)
	}
	if _, hasPending, err := sqlStore.Compaction.GetPendingCompactionEnrichment(ctx, sess.ID); err != nil || !hasPending {
		t.Fatalf("pending stage unexpectedly cleared on non-boundary append: ok=%v err=%v", hasPending, err)
	}
}

// TestPendingEnrichmentAdoptedOnInjectedNecessaryCut verifies that a staged
// enrichment waiting behind a held prefix is atomically promoted when an
// injected eligible boundary (working-set necessary cut) arrives.
func TestPendingEnrichmentAdoptedOnInjectedNecessaryCut(t *testing.T) {
	ctx := t.Context()
	cfg := compaction.DefaultCompactionConfig()
	cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 65536, HardCeilingPct: 61, TargetPct: 31})
	svc, sqlStore, sess, canonical := seedEnrichmentFixture(t, cfg)

	// Establish active prefix and spend discretionary budget.
	_, err := svc.Load(ctx, sess)
	testutil.FailErr(t, "initial load", err)
	view1, _, err := sqlStore.Compaction.GetCompactionView(ctx, sess.ID)
	testutil.FailErr(t, "get baseline", err)
	_ = svc.enrichment.claimDiscretionary(sess.ID, "prior-episode")

	// Stage valid enrichment behind the held prefix.
	enriched := messageview.CloneContinuation(view1.Continuation)
	enriched.SummaryThroughOrd = canonical[len(canonical)-1].Ord
	enriched.Summary.Facts = []messageview.ContinuationSummaryItem{{Text: "deferred fact", StartOrd: canonical[0].Ord, EndOrd: enriched.SummaryThroughOrd}}
	testutil.FailErr(t, "stage deferred enrichment", publishTestSynthesis(ctx, svc, compaction.SessionInfo{ID: sess.ID}, *view1, enriched))

	if cur, _, err := sqlStore.Compaction.GetCompactionView(ctx, sess.ID); err != nil || cur.Generation != 1 {
		t.Fatalf("expected active view held at gen 1, got gen=%d err=%v", cur.Generation, err)
	}

	// Inject a necessary working-set cut by appending > ActiveTurnWorkingSetRows.
	for i := range ActiveTurnWorkingSetRows/2 + 4 {
		testutil.FailErr(t, "append exchange", sqlStore.Transcript.AppendMessages(ctx, sess.ID, turnExchange(2000+i, "x")...))
	}
	_, err = svc.Load(ctx, sess)
	testutil.FailErr(t, "load across necessary cut", err)

	if sess.CompactionGeneration != 2 {
		t.Fatalf("expected staged enrichment promoted to gen 2 on necessary cut, got gen %d", sess.CompactionGeneration)
	}
	if _, hasPending, err := sqlStore.Compaction.GetPendingCompactionEnrichment(ctx, sess.ID); err != nil || hasPending {
		t.Fatalf("expected pending stage cleared after promotion, got ok=%v err=%v", hasPending, err)
	}
}

// TestPendingEnrichmentAdoptedOnRealRestartAndSpillOwnership verifies that a
// staged enrichment survives a real restart (fresh SQL store + fresh history
// Service) with its spills retained, promotes idempotently on cold open, and
// cleans up old spills.
func TestPendingEnrichmentAdoptedOnRealRestartAndSpillOwnership(t *testing.T) {
	ctx := t.Context()
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "store.db")
	sqlDB := testdbfixture.OpenPath(t, dbPath)
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, t.TempDir())
	st := store.NewSQL(sqlDB)
	st.SetDataDir(dataDir)
	hostDir, err := project.EnsureHostDataDir(dataDir, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "ensure project dir", err)

	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "append messages", st.Transcript.AppendMessages(ctx, sess.ID,
		api.Message{ID: "opener", Role: api.MessageRoleUser, Content: "task"},
		api.Message{ID: "m1", Role: api.MessageRoleAssistant, Content: "work"},
	))
	msgs, err := st.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "read messages", err)

	out := tooloutput.SpillWholeToolOutput(ctx, hostDir, tooloutput.Screened(strings.Repeat("restart spill ", 32)), 0)
	spillRel := out.SpillPath
	spillPath := tooloutput.DiskPath(hostDir, spillRel)
	settled := time.Now().Add(-2 * time.Minute)
	testutil.FailErr(t, "age spill", os.Chtimes(spillPath, settled, settled))

	testutil.FailErr(t, "publish gen 1", st.Compaction.PutCompactionView(ctx, sess.ID, store.CompactionView{
		Generation:        1,
		CoveredThroughOrd: msgs[1].Ord,
		CoveredThroughID:  msgs[1].ID,
		SourceSeq:         msgs[1].Seq,
		Messages:          []api.Message{{ID: "sum", Role: api.MessageRoleAssistant, Content: "baseline"}},
	}))
	staged, err := st.Compaction.StagePendingCompactionEnrichment(ctx, sess.ID, store.PendingCompactionEnrichment{
		SourceGeneration:  1,
		EpisodeID:         compactionEpisodeID(1, msgs[1].Ord, msgs[1].ID, msgs[1].Seq),
		ChunkRevision:     msgs[1].Ord,
		CoveredThroughOrd: msgs[1].Ord,
		CoveredThroughID:  msgs[1].ID,
		SourceSeq:         msgs[1].Seq,
		Messages: []api.Message{{
			ID:         "sum",
			Role:       api.MessageRoleTool,
			Content:    "enriched: " + spillRel,
			ToolResult: &api.ToolResult{Content: spillRel},
		}},
	})
	testutil.FailErr(t, "stage enrichment before restart", err)
	if !staged {
		t.Fatal("expected enrichment to stage")
	}

	// Simulate real restart: new store + new Service (empty cutoffs).
	restartedStore := store.NewSQL(sqlDB)
	restartedStore.SetDataDir(dataDir)
	restartedSvc := &Service{
		sessionStore:    restartedStore.Sessions,
		transcriptStore: restartedStore.Transcript,
		compactionStore: restartedStore.Compaction,
		recordsReadable: func(context.Context, *api.Session) bool { return true },
	}
	restartedSess, err := restartedStore.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "get session after restart", err)

	// Cold open Load promotes staged enrichment atomically and retains transferred spill.
	_, err = restartedSvc.Load(ctx, restartedSess)
	testutil.FailErr(t, "cold open load after restart", err)
	if restartedSess.CompactionGeneration != 2 {
		t.Fatalf("generation after restart load = %d, want 2", restartedSess.CompactionGeneration)
	}
	if _, ok, err := restartedStore.Compaction.GetPendingCompactionEnrichment(ctx, sess.ID); err != nil || ok {
		t.Fatalf("expected stage cleared after restart promotion, got ok=%v err=%v", ok, err)
	}
	if _, err := os.Lstat(spillPath); err != nil {
		t.Fatalf("transferred spill missing after restart promotion: %v", err)
	}

	// Subsequent Load is idempotent.
	_, err = restartedSvc.Load(ctx, restartedSess)
	testutil.FailErr(t, "second load after restart", err)
	if restartedSess.CompactionGeneration != 2 {
		t.Fatalf("generation changed on idempotent second load: %d", restartedSess.CompactionGeneration)
	}

	// Conflicting foreground replacement (gen 3) supersedes and reclaims aged spill.
	testutil.FailErr(t, "conflicting foreground replacement", restartedStore.Compaction.PutCompactionView(ctx, sess.ID, store.CompactionView{
		Generation:        3,
		CoveredThroughOrd: msgs[1].Ord,
		CoveredThroughID:  msgs[1].ID,
		SourceSeq:         msgs[1].Seq,
		Messages:          []api.Message{{ID: "sum", Role: api.MessageRoleAssistant, Content: "replaced"}},
	}))
	if _, err := os.Lstat(spillPath); !os.IsNotExist(err) {
		t.Fatalf("expected superseded spill reclaimed, got err=%v", err)
	}
}

type failingPromoteCompaction struct {
	Compaction
	failPromote error
}

func (f *failingPromoteCompaction) PromotePendingCompactionEnrichment(ctx context.Context, sessionID string, expected store.PendingCompactionEnrichment) (bool, error) {
	if f.failPromote != nil {
		return false, f.failPromote
	}
	return f.Compaction.PromotePendingCompactionEnrichment(ctx, sessionID, expected)
}

// TestPendingEnrichmentFirstSerializedRequestAtCutAndRollback verifies that
// FitRequest surfaces promotion errors without corrupting prior state, and on
// retry atomically promotes and recomputes the very first serialized request
// from the promoted view including a changed coverage boundary.
func TestPendingEnrichmentFirstSerializedRequestAtCutAndRollback(t *testing.T) {
	ctx := t.Context()
	cfg := compaction.DefaultCompactionConfig()
	cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 16384, TriggerPct: 37, HardCeilingPct: 37, TargetPct: 18})
	svc, sqlStore, sess, canonical := seedEnrichmentFixture(t, cfg)

	// Append enough history so FitRequest will hit a necessary hard-fit cut,
	// and stage a pending enrichment that extends coverage past the baseline.
	body := strings.Repeat("recorded observation ", 30)
	for i := range 24 {
		testutil.FailErr(t, "append exchange", sqlStore.Transcript.AppendMessages(ctx, sess.ID, turnExchange(6000+i, body)...))
	}
	allRows, err := sqlStore.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "read all messages", err)
	extendedRow := allRows[len(canonical)+10]

	// Establish active prefix at gen 1 and spend discretionary budget.
	loaded, err := svc.Load(ctx, sess)
	testutil.FailErr(t, "initial load", err)
	_ = svc.enrichment.claimDiscretionary(sess.ID, "prior-ep")

	promotedSummary := "PROMOTED_EXTENDED_COVERAGE_SUMMARY"
	promotedRecord := &messageview.Continuation{
		Format:            messageview.ContinuationFormat,
		Window:            cfg.ModelContextWindow,
		ThroughOrd:        extendedRow.Ord,
		SummaryThroughOrd: extendedRow.Ord,
		Summary:           messageview.ContinuationSummary{Facts: []messageview.ContinuationSummaryItem{{Text: promotedSummary, StartOrd: canonical[0].Ord, EndOrd: extendedRow.Ord}}},
	}
	renderedText, err := compaction.RenderContinuation(ctx, promotedRecord, 0)
	testutil.FailErr(t, "render promoted continuation", err)
	staged, err := sqlStore.Compaction.StagePendingCompactionEnrichment(ctx, sess.ID, store.PendingCompactionEnrichment{
		SourceGeneration:  1,
		EpisodeID:         compactionEpisodeID(1, extendedRow.Ord, extendedRow.ID, extendedRow.Seq),
		ChunkRevision:     2,
		CoveredThroughOrd: extendedRow.Ord,
		CoveredThroughID:  extendedRow.ID,
		SourceSeq:         extendedRow.Seq,
		Continuation:      promotedRecord,
		Messages: []api.Message{{
			ID:           "summary",
			Role:         api.MessageRoleAssistant,
			Content:      renderedText,
			ContentParts: []api.MessageContentPart{{Content: renderedText, Source: "compaction_summary"}},
		}},
	})
	testutil.FailErr(t, "stage extended coverage enrichment", err)
	if !staged {
		t.Fatal("expected extended enrichment to stage")
	}

	// Wrap store to inject a promotion error and verify FitRequest surfaces it
	// while leaving prior active view and staged enrichment intact.
	injectedErr := errors.New("injected promotion failure")
	faulty := &failingPromoteCompaction{Compaction: sqlStore.Compaction, failPromote: injectedErr}
	svc.compactionStore = faulty

	frame := strings.Repeat("Standing instructions. ", 1800)
	budgets := fixedBudgets{window: cfg.ModelContextWindow}
	_, err = svc.FitRequest(ctx, sess, loaded, requestFor(sess, frame, loaded), budgets, nil)
	if !errors.Is(err, injectedErr) {
		t.Fatalf("expected FitRequest to surface promotion error, got %v", err)
	}
	if sess.CompactionGeneration != 1 {
		t.Fatalf("session generation changed on failed promotion: %d", sess.CompactionGeneration)
	}
	if _, hasPending, pErr := sqlStore.Compaction.GetPendingCompactionEnrichment(ctx, sess.ID); pErr != nil || !hasPending {
		t.Fatalf("pending stage lost after failed promotion: ok=%v err=%v", hasPending, pErr)
	}

	// Clear the failure and retry FitRequest: the very first serialized request
	// at the cut must reflect the promoted view and its extended coverage boundary.
	faulty.failPromote = nil
	fitted, err := svc.FitRequest(ctx, sess, loaded, requestFor(sess, frame, loaded), budgets, nil)
	testutil.FailErr(t, "fit request after clearing promotion error", err)
	if fitted.Debug.HistoryCut.Generation != 2 {
		t.Fatalf("first serialized request generation = %d, want 2", fitted.Debug.HistoryCut.Generation)
	}
	if fitted.Debug.HistoryCut.CoveredThroughOrd != extendedRow.Ord {
		t.Fatalf("first serialized request CoveredThroughOrd = %d, want extended %d", fitted.Debug.HistoryCut.CoveredThroughOrd, extendedRow.Ord)
	}
	foundPromoted := false
	for _, msg := range fitted.Messages {
		if strings.Contains(msg.Content, promotedSummary) {
			foundPromoted = true
			break
		}
	}
	if !foundPromoted {
		t.Fatal("first serialized request at the cut did not contain the promoted summary")
	}
}

func TestRealSynthesisOutOfOrderSameWatermarkMonotonicRevision(t *testing.T) {
	ctx := t.Context()
	cfg := compaction.DefaultCompactionConfig()
	cfg.SummaryInputTokens, cfg.SummaryMessageTokens = 900, 500
	svc, sqlStore, sess, canonical := seedEnrichmentFixture(t, cfg)
	svc.Gate = lifecycle.New(sqlStore.Sessions)
	svc.Runner = NewRunner()

	// Establish active prefix and spend discretionary adoption so both
	// real synthesis runs stage into pending_compaction_enrichments.
	_, err := svc.Load(ctx, sess)
	testutil.FailErr(t, "initial load", err)
	_ = svc.enrichment.claimDiscretionary(sess.ID, "prior-ep")

	view1, ok, err := sqlStore.Compaction.GetCompactionView(ctx, sess.ID)
	testutil.FailErr(t, "get baseline view", err)
	if !ok {
		t.Fatal("baseline view missing")
	}

	token, err := svc.Gate.Capture(ctx, sess.ID)
	testutil.FailErr(t, "capture turn token", err)

	enteredA := make(chan struct{})
	releaseA := make(chan struct{})
	var onceA sync.Once
	modelA := &synthesisTestModel{callback: func() (string, error) {
		onceA.Do(func() {
			close(enteredA)
			<-releaseA
		})
		return `{"facts":["OLDER_PRODUCER_A_FACT"],"completed":[],"reacquire":[]}`, nil
	}}
	modelB := &synthesisTestModel{callback: func() (string, error) {
		return `{"facts":["NEWER_PRODUCER_B_FACT"],"completed":[],"reacquire":[]}`, nil
	}}
	compA := compaction.NewSimpleCompactor(cfg, modelA)
	compB := compaction.NewSimpleCompactor(cfg, modelB)

	// Start A first so it owns the lower revision.
	doneA := make(chan struct{})
	go func() {
		defer close(doneA)
		svc.continuationEnricher().run(ctx, token, compA, compaction.SessionInfo{ID: sess.ID}, canonical, *view1)
	}()
	finishA := sync.OnceFunc(func() {
		close(releaseA)
		<-doneA
	})
	defer finishA()
	select {
	case <-enteredA:
	case <-doneA:
		t.Fatal("producer A exited before synthesis")
	}

	// Allow B to synthesize against the same watermark.
	svc.synthesisAttempts.Delete(sess.ID)
	svc.continuationEnricher().run(ctx, token, compB, compaction.SessionInfo{ID: sess.ID}, canonical, *view1)

	stagedAfterB, ok, err := sqlStore.Compaction.GetPendingCompactionEnrichment(ctx, sess.ID)
	testutil.FailErr(t, "get stage after producer B", err)
	if !ok || stagedAfterB == nil || stagedAfterB.Continuation == nil {
		t.Fatal("expected producer B to stage enrichment")
	}
	if !carriesFact(stagedAfterB.Continuation, "NEWER_PRODUCER_B_FACT") {
		t.Fatalf("unexpected staged facts after B: %+v", stagedAfterB.Continuation.Summary.Facts)
	}
	revB := stagedAfterB.ChunkRevision

	finishA()

	stagedAfterA, ok, err := sqlStore.Compaction.GetPendingCompactionEnrichment(ctx, sess.ID)
	testutil.FailErr(t, "get stage after late producer A", err)
	if !ok || stagedAfterA == nil || stagedAfterA.Continuation == nil {
		t.Fatal("expected stage to remain after late producer A")
	}
	if stagedAfterA.ChunkRevision != revB {
		t.Fatalf("late producer A changed chunk revision from %d to %d", revB, stagedAfterA.ChunkRevision)
	}
	if !carriesFact(stagedAfterA.Continuation, "NEWER_PRODUCER_B_FACT") {
		t.Fatalf("late producer A overwrote newer same-watermark candidate: %+v", stagedAfterA.Continuation.Summary.Facts)
	}
}

func carriesFact(record *messageview.Continuation, text string) bool {
	return slices.ContainsFunc(record.Summary.Facts, func(item messageview.ContinuationSummaryItem) bool { return item.Text == text })
}

type failingGetPendingCompaction struct {
	Compaction
	getErr error
}

func (f *failingGetPendingCompaction) GetPendingCompactionEnrichment(ctx context.Context, sessionID string) (*store.PendingCompactionEnrichment, bool, error) {
	if f.getErr != nil {
		return nil, false, f.getErr
	}
	return f.Compaction.GetPendingCompactionEnrichment(ctx, sessionID)
}

// TestPendingEnrichmentRestartWithDamagedStageAndRevisionErrorPropagation
// verifies cold-open restart cleanup of a damaged pending row (reclaiming its
// unreferenced spill while keeping active view intact) and error propagation
// from the enrichment revision clock.
func TestPendingEnrichmentRestartWithDamagedStageAndRevisionErrorPropagation(t *testing.T) {
	ctx := t.Context()
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "store.db")
	sqlDB := testdbfixture.OpenPath(t, dbPath)
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, t.TempDir())
	st := store.NewSQL(sqlDB)
	st.SetDataDir(dataDir)
	hostDir, err := project.EnsureHostDataDir(dataDir, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "ensure project dir", err)

	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "append messages", st.Transcript.AppendMessages(ctx, sess.ID,
		api.Message{ID: "opener", Role: api.MessageRoleUser, Content: "task"},
		api.Message{ID: "m1", Role: api.MessageRoleAssistant, Content: "work"},
	))
	msgs, err := st.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "read messages", err)

	out := tooloutput.SpillWholeToolOutput(ctx, hostDir, tooloutput.Screened(strings.Repeat("damaged restart spill ", 32)), 0)
	damagedRel := out.SpillPath
	damagedPath := tooloutput.DiskPath(hostDir, damagedRel)
	settled := time.Now().Add(-2 * time.Minute)
	testutil.FailErr(t, "age damaged spill", os.Chtimes(damagedPath, settled, settled))

	testutil.FailErr(t, "publish gen 1", st.Compaction.PutCompactionView(ctx, sess.ID, store.CompactionView{
		Generation:        1,
		CoveredThroughOrd: msgs[1].Ord,
		CoveredThroughID:  msgs[1].ID,
		SourceSeq:         msgs[1].Seq,
		Messages:          []api.Message{{ID: "sum", Role: api.MessageRoleAssistant, Content: "baseline"}},
	}))
	_, err = sqlDB.ExecContext(ctx, `INSERT INTO pending_compaction_enrichments
		(session_id, source_generation, episode_id, chunk_revision, covered_through_ord, covered_through_message_id, source_seq, view_json, tokens_before, tokens_after, created_at)
		VALUES (?, 1, 'ep:1:corrupt', 777, ?, ?, ?, '{"format":99,"messages":[]}', 100, 50, '2026-01-01T00:00:00Z')`,
		sess.ID, msgs[1].Ord, msgs[1].ID, msgs[1].Seq)
	testutil.FailErr(t, "seed damaged pending row", err)
	_, err = sqlDB.ExecContext(ctx, `INSERT INTO pending_compaction_spill_refs (session_id, project_id, rel_path) VALUES (?, ?, ?)`,
		sess.ID, testdbseed.DefaultProjectID, damagedRel)
	testutil.FailErr(t, "seed damaged spill ref", err)

	// Restart with fresh store + Service: cold open Load cleans up the damaged
	// stage, reclaims damagedRel, and preserves gen 1 active view.
	restartedStore := store.NewSQL(sqlDB)
	restartedStore.SetDataDir(dataDir)
	restartedSvc := &Service{
		sessionStore:    restartedStore.Sessions,
		transcriptStore: restartedStore.Transcript,
		compactionStore: restartedStore.Compaction,
		recordsReadable: func(context.Context, *api.Session) bool { return true },
	}
	restartedSess, err := restartedStore.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "get session after restart", err)

	_, err = restartedSvc.Load(ctx, restartedSess)
	testutil.FailErr(t, "cold open load with damaged pending row", err)
	if restartedSess.CompactionGeneration != 1 {
		t.Fatalf("generation = %d, want 1 preserved", restartedSess.CompactionGeneration)
	}
	if _, ok, err := restartedStore.Compaction.GetPendingCompactionEnrichment(ctx, sess.ID); err != nil || ok {
		t.Fatalf("expected damaged row cleared on restart load, got ok=%v err=%v", ok, err)
	}
	if _, err := os.Lstat(damagedPath); !os.IsNotExist(err) {
		t.Fatalf("damaged row spill should have been reclaimed, got err=%v", err)
	}

	// Verify the revision clock propagates lookup errors instead of swallowing them.
	lookupErr := errors.New("pending lookup storage error")
	restartedSvc.compactionStore = &failingGetPendingCompaction{Compaction: restartedStore.Compaction, getErr: lookupErr}
	if _, err := restartedSvc.enrichment.nextRevision(ctx, restartedSvc.compactionStore, sess.ID); !errors.Is(err, lookupErr) {
		t.Fatalf("nextRevision error = %v, want %v", err, lookupErr)
	}
}

// TestConsistentSnapshotNecessaryCutPromotesPendingEnrichmentAndHoldsReserve
// exercises the real SQLite single-snapshot projection together with
// reserve-qualified cutoff advancement and necessary-cut pending enrichment
// promotion.
func TestConsistentSnapshotNecessaryCutPromotesPendingEnrichmentAndHoldsReserve(t *testing.T) {
	ctx := t.Context()
	cfg := compaction.DefaultCompactionConfig()
	cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 65536, HardCeilingPct: 61, TargetPct: 31})
	svc, sqlStore, sess, canonical := seedEnrichmentFixture(t, cfg)

	// Initial Load establishes both cutoff and continuity state from one
	// snapshot.
	_, err := svc.Load(ctx, sess)
	testutil.FailErr(t, "initial consistent-snapshot load", err)
	if _, hasPrior := svc.continuity.priorSnapshot(sess.ID); !hasPrior {
		t.Fatal("expected continuity snapshot committed via projectFromConsistentSnapshot")
	}

	view1, ok, err := sqlStore.Compaction.GetCompactionView(ctx, sess.ID)
	testutil.FailErr(t, "get baseline view", err)
	if !ok {
		t.Fatal("baseline view missing")
	}

	// Spend discretionary budget so a new enrichment waits durably in the stage.
	_ = svc.enrichment.claimDiscretionary(sess.ID, "prior-ep")
	deferredFact := "CONSISTENT_SNAPSHOT_PROMOTED_FACT"
	enriched := messageview.CloneContinuation(view1.Continuation)
	enriched.SummaryThroughOrd = canonical[len(canonical)-1].Ord
	enriched.Summary.Facts = []messageview.ContinuationSummaryItem{{Text: deferredFact, StartOrd: canonical[0].Ord, EndOrd: enriched.SummaryThroughOrd}}
	testutil.FailErr(t, "stage deferred enrichment", publishTestSynthesis(ctx, svc, compaction.SessionInfo{ID: sess.ID}, *view1, enriched))

	// Pure append within working-set reserve must hold both cutoff and gen 1
	// through projectFromConsistentSnapshot (no premature promotion).
	testutil.FailErr(t, "append within reserve", sqlStore.Transcript.AppendMessages(ctx, sess.ID, turnExchange(8000, "x")...))
	_, err = svc.Load(ctx, sess)
	testutil.FailErr(t, "load within reserve", err)
	if sess.CompactionGeneration != 1 {
		t.Fatalf("generation advanced prematurely to %d on append within reserve", sess.CompactionGeneration)
	}
	if _, hasPending, pErr := sqlStore.Compaction.GetPendingCompactionEnrichment(ctx, sess.ID); pErr != nil || !hasPending {
		t.Fatalf("pending stage cleared prematurely: ok=%v err=%v", hasPending, pErr)
	}

	// Append enough exchanges to force a necessary working-set cut through
	// projectFromConsistentSnapshot: must atomically promote via CAS, re-read
	// the consistent snapshot, and reflect gen 2 + promoted summary immediately.
	for i := range ActiveTurnWorkingSetRows/2 + 4 {
		testutil.FailErr(t, "append exchange", sqlStore.Transcript.AppendMessages(ctx, sess.ID, turnExchange(8100+i, "x")...))
	}
	loaded, err := svc.Load(ctx, sess)
	testutil.FailErr(t, "load across necessary cut via consistent snapshot", err)
	if sess.CompactionGeneration != 2 {
		t.Fatalf("generation after necessary cut = %d, want 2", sess.CompactionGeneration)
	}
	if _, hasPending, pErr := sqlStore.Compaction.GetPendingCompactionEnrichment(ctx, sess.ID); pErr != nil || hasPending {
		t.Fatalf("pending stage still present after necessary-cut promotion: ok=%v err=%v", hasPending, pErr)
	}
	applied := svc.ApplyView(ctx, sess, loaded)
	foundFact := false
	for _, msg := range applied {
		if strings.Contains(msg.Content, deferredFact) {
			foundFact = true
			break
		}
	}
	if !foundFact {
		t.Fatal("promoted summary fact absent from projection after consistent-snapshot necessary cut")
	}
	prior, hasPrior := svc.continuity.priorSnapshot(sess.ID)
	if !hasPrior || prior.Generation != 2 {
		t.Fatalf("continuity tracker not updated to promoted generation 2: ok=%v gen=%d", hasPrior, prior.Generation)
	}
}

func publishTestSynthesis(ctx context.Context, svc *Service, info compaction.SessionInfo, snapshot store.CompactionView, enriched *messageview.Continuation) error {
	_, err := publishTestSynthesisOutcome(ctx, svc, info, snapshot, enriched)
	return err
}

func publishTestSynthesisOutcome(ctx context.Context, svc *Service, info compaction.SessionInfo, snapshot store.CompactionView, enriched *messageview.Continuation) (bool, error) {
	chunkRevision, err := svc.enrichment.nextRevision(ctx, svc.compactionStore, info.ID)
	if err != nil {
		return false, err
	}
	sc := compaction.NewSimpleCompactor(compaction.DefaultCompactionConfig(), nil)
	return svc.continuationEnricher().publishWithRevision(ctx, sc, info, snapshot, enriched, chunkRevision)
}
