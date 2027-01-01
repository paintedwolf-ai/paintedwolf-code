package history

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/db"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/limits"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/pkg/api"
)

type countingFixtureSummarizer struct {
	mu      sync.Mutex
	synth   int
	page    int // Continues across a reopen: facts with equal text are merged.
	chunk   int
	inner   llmtest.Summarizer
	onSynth func(call int) error
}

func newCountingFixtureSummarizer(text string) *countingFixtureSummarizer {
	return &countingFixtureSummarizer{
		inner: llmtest.Summarizer{
			Text:       text,
			Structured: compaction.SummaryFormatRequested,
		},
	}
}

func (s *countingFixtureSummarizer) Summarize(ctx context.Context, system, content string, maxTokens int) (string, error) {
	if compaction.SummaryFormatRequested(ctx) {
		s.mu.Lock()
		s.synth++
		s.page++
		call, page := s.synth, s.page
		hook := s.onSynth
		s.mu.Unlock()
		if hook != nil {
			if err := hook(call); err != nil {
				return "", err
			}
		}
		return llmtest.SummaryJSON(fmt.Sprintf("%s page %d.", s.inner.Text, page))
	}
	s.mu.Lock()
	s.chunk++
	s.mu.Unlock()
	return s.inner.Summarize(ctx, system, content, maxTokens)
}

func (s *countingFixtureSummarizer) synthCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.synth
}

func (s *countingFixtureSummarizer) resetCounts() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.synth = 0
	s.chunk = 0
}

type stagingPublicOutcome struct {
	generation        int
	coveredThroughOrd int64
	throughOrd        int64
	summaryThroughOrd int64
	unsummarizedGap   int64
	reason            string
	sourceCount       int
	retainedHandles   map[string][]string
	tailMessageIDs    []string
	tailOrdinals      []int64
	factTexts         []string
	appliedSummary    string
	projectedSummary  string
}

func normalizeFixtureFactText(text string) string {
	if idx := strings.LastIndex(text, " page "); idx > 0 {
		return strings.TrimSpace(text[:idx])
	}
	return strings.TrimSpace(text)
}

type durableHistoryHarness struct {
	dataDir    string
	dbPath     string
	projectDir string
	sqlDB      *db.Store
	store      *store.Repositories
	svc        *Service
	summarizer *countingFixtureSummarizer
	cfg        compaction.CompactionConfig
}

func openDurableHistoryHarness(t *testing.T, dataDir, dbPath, projectDir string, cfg compaction.CompactionConfig, initProject bool) *durableHistoryHarness {
	t.Helper()
	sqlDB := testdbfixture.OpenPath(t, dbPath)
	if initProject {
		testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, projectDir)
	}
	st := store.NewSQL(sqlDB)
	st.SetDataDir(dataDir)
	workspace := sessionscope.New(st.Sessions)
	svc := New(st.Sessions, st.Transcript, st.Compaction, lifecycle.New(st.Sessions), workspace, limits.New(settings.DefaultSessionLimits(), workspace), nil, func(context.Context, *api.Session) bool { return true })
	svc.SetDataDir(dataDir)
	summarizer := newCountingFixtureSummarizer("Deterministic recovered observation")
	svc.SetCompactor(compaction.NewSimpleCompactor(cfg, summarizer))
	return &durableHistoryHarness{
		dataDir:    dataDir,
		dbPath:     dbPath,
		projectDir: projectDir,
		sqlDB:      sqlDB,
		store:      st,
		svc:        svc,
		summarizer: summarizer,
		cfg:        cfg,
	}
}

func (h *durableHistoryHarness) close(t *testing.T) {
	t.Helper()
	testutil.FailErr(t, "wait synthesis before close", h.svc.Runner.WaitContext(t.Context()))
	testutil.FailErr(t, "close sqlite db", h.sqlDB.Close())
}

func (h *durableHistoryHarness) reopen(t *testing.T) *durableHistoryHarness {
	t.Helper()
	h.close(t)
	next := openDurableHistoryHarness(t, h.dataDir, h.dbPath, h.projectDir, h.cfg, false)
	next.summarizer.page = h.summarizer.page
	return next
}

func seedMultiPassCompactionSession(t *testing.T, h *durableHistoryHarness, pairCount int) (*api.Session, []api.Message) {
	t.Helper()
	ctx := t.Context()
	sess, err := h.store.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create staging recovery session", err)

	msgs := []api.Message{{
		ID:      "stage-opener-request",
		Role:    api.MessageRoleUser,
		Origin:  api.MessageOriginUser,
		Content: "Inspect repository boundaries and retain verification evidence.",
	}}
	exitZero := 0
	for i := 1; i <= pairCount; i++ {
		callID := fmt.Sprintf("stage-call-%03d", i)
		handles := []string{
			fmt.Sprintf("command#stage-handle-%03d", i),
			fmt.Sprintf("read#stage-handle-%03d", i),
		}
		msgs = append(msgs,
			api.Message{
				ID:        fmt.Sprintf("stage-asst-%03d", i),
				Role:      api.MessageRoleAssistant,
				Content:   fmt.Sprintf("Step %03d observation: %s", i, strings.Repeat("module boundary detail ", 150)),
				ToolCalls: []api.ToolCall{{ID: callID, Name: "command", Args: map[string]any{"command": fmt.Sprintf("cat pkg/mod_%03d.go", i)}}},
			},
			api.Message{
				ID:              fmt.Sprintf("stage-tool-%03d", i),
				Role:            api.MessageRoleTool,
				EvidenceHandles: handles,
				ToolResult: &api.ToolResult{
					ToolCallID:     callID,
					Tool:           "command",
					Outcome:        api.ToolResultOutcomeCompleted,
					Content:        fmt.Sprintf("Tool %03d output: %s", i, strings.Repeat("verified line ", 200)),
					Invocation:     &api.InvocationReceipt{ID: fmt.Sprintf("stage-rcpt-%03d", i), ToolCallID: callID, Tool: "command", Invoked: new(true), Status: "completed", SourceVerdict: "passed"},
					CommandProgram: &api.CommandProgramReceipt{ID: fmt.Sprintf("stage-prog-%03d", i), ParentReceiptID: fmt.Sprintf("stage-rcpt-%03d", i), State: "completed", StatusCode: &exitZero},
				},
			},
		)
	}
	testutil.FailErr(t, "append multi-pass history", h.store.Transcript.AppendMessages(ctx, sess.ID, msgs...))
	canonical, err := h.store.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "read canonical messages", err)
	return sess, canonical
}

func runPassAndWait(t *testing.T, svc *Service, sessionID string) {
	t.Helper()
	svc.runBackgroundCompaction(t.Context(), sessionID)
	testutil.FailErr(t, "wait synthesis pass", svc.Runner.WaitContext(t.Context()))
}

func effectiveViewContinuation(t *testing.T, st *store.Repositories, sessionID string) (*store.CompactionView, *messageview.Continuation, *store.PendingCompactionEnrichment) {
	t.Helper()
	ctx := t.Context()
	view, ok, err := st.Compaction.GetCompactionView(ctx, sessionID)
	testutil.FailErr(t, "get compaction view", err)
	if !ok || view == nil || view.Continuation == nil {
		t.Fatalf("expected active compaction view with continuation, got ok=%v view=%+v", ok, view)
	}
	pending, staged, err := st.Compaction.GetPendingCompactionEnrichment(ctx, sessionID)
	testutil.FailErr(t, "get pending compaction enrichment", err)
	if staged && pending != nil && !pending.Corrupt && pending.Continuation != nil && pending.SourceGeneration == view.Generation {
		return view, pending.Continuation, pending
	}
	return view, view.Continuation, pending
}

func capturePublicOutcome(t *testing.T, h *durableHistoryHarness, sessionID string, cfg compaction.CompactionConfig) stagingPublicOutcome {
	t.Helper()
	ctx := t.Context()
	sess, err := h.store.Sessions.Get(ctx, sessionID)
	testutil.FailErr(t, "reload session for outcome", err)
	callsBeforeCapture := h.summarizer.synthCalls()
	loaded, err := h.svc.Load(ctx, sess)
	testutil.FailErr(t, "load session for outcome", err)
	testutil.FailErr(t, "wait after outcome load", h.svc.Runner.WaitContext(ctx))
	if gotCalls := h.summarizer.synthCalls(); gotCalls != callsBeforeCapture {
		t.Fatalf("outcome Load scheduled %d unexpected synthesis calls", gotCalls-callsBeforeCapture)
	}
	applied := h.svc.ApplyView(ctx, sess, loaded)
	projected, err := h.svc.Project(ctx, sess)
	testutil.FailErr(t, "project session for outcome", err)

	view, ok, err := h.store.Compaction.GetCompactionView(ctx, sessionID)
	testutil.FailErr(t, "read view for outcome", err)
	if !ok || view == nil || view.Continuation == nil {
		t.Fatalf("missing active view/continuation in public outcome: ok=%v", ok)
	}
	cont := view.Continuation
	if len(cont.Sources) > cfg.MaxContinuationSources {
		t.Fatalf("continuation sources = %d, exceeds limit %d", len(cont.Sources), cfg.MaxContinuationSources)
	}

	// Verify both the production Load->ApplyView path and Project emit ordered
	// canonical rows represented once with one summary and matching tails.
	tailIDs, tailOrds := assertOrderedPromptProjection(t, "Load->ApplyView", applied)
	projIDs, projOrds := assertOrderedPromptProjection(t, "Project", projected)
	appliedSummary := compactionSummaryContent(applied)
	projectedSummary := compactionSummaryContent(projected)
	if !slices.Equal(tailIDs, projIDs) || !slices.Equal(tailOrds, projOrds) {
		t.Fatalf("Load->ApplyView vs Project canonical tail mismatch:\n Load->ApplyView ids=%v ords=%v\n Project         ids=%v ords=%v",
			tailIDs, tailOrds, projIDs, projOrds)
	}

	retainedHandles := make(map[string][]string)
	for _, src := range cont.Sources {
		if len(src.Handles) > 0 {
			retainedHandles[src.MessageID] = append([]string(nil), src.Handles...)
		}
	}
	factTexts := make([]string, 0, len(cont.Summary.Facts))
	for _, fact := range cont.Summary.Facts {
		normalized := normalizeFixtureFactText(fact.Text)
		if normalized != "" {
			factTexts = append(factTexts, normalized)
		}
	}

	return stagingPublicOutcome{
		generation:        view.Generation,
		coveredThroughOrd: view.CoveredThroughOrd,
		throughOrd:        cont.ThroughOrd,
		summaryThroughOrd: cont.SummaryThroughOrd,
		unsummarizedGap:   cont.UnsummarizedGapOrd,
		reason:            cont.Reason,
		sourceCount:       len(cont.Sources),
		retainedHandles:   retainedHandles,
		tailMessageIDs:    tailIDs,
		tailOrdinals:      tailOrds,
		factTexts:         factTexts,
		appliedSummary:    appliedSummary,
		projectedSummary:  projectedSummary,
	}
}

func compactionSummaryContent(msgs []api.Message) string {
	for _, msg := range msgs {
		if messageview.IsCompactionSummary(msg.ContentParts) {
			return msg.Content
		}
	}
	return ""
}

func assertOrderedPromptProjection(t *testing.T, label string, msgs []api.Message) ([]string, []int64) {
	t.Helper()
	seenIDs := make(map[string]bool, len(msgs))
	summaryCount := 0
	var tailIDs []string
	var tailOrds []int64
	var lastOrd int64
	for _, msg := range msgs {
		if messageview.IsCompactionSummary(msg.ContentParts) {
			summaryCount++
			continue
		}
		if msg.ID != "" {
			if seenIDs[msg.ID] {
				t.Fatalf("%s: duplicate canonical message %q in public outcome", label, msg.ID)
			}
			seenIDs[msg.ID] = true
		}
		if msg.Ord > 0 {
			if msg.Ord <= lastOrd {
				t.Fatalf("%s: out-of-order canonical ordinal %d after %d in public outcome", label, msg.Ord, lastOrd)
			}
			lastOrd = msg.Ord
			tailIDs = append(tailIDs, msg.ID)
			tailOrds = append(tailOrds, msg.Ord)
		}
	}
	if summaryCount != 1 {
		t.Fatalf("%s: compaction summary count = %d, want 1", label, summaryCount)
	}
	return tailIDs, tailOrds
}

func assertEquivalentPublicOutcome(t *testing.T, label string, got, want stagingPublicOutcome) {
	t.Helper()
	if got.coveredThroughOrd != want.coveredThroughOrd ||
		got.throughOrd != want.throughOrd ||
		got.summaryThroughOrd != want.summaryThroughOrd ||
		got.unsummarizedGap != want.unsummarizedGap ||
		got.reason != want.reason {
		t.Fatalf("%s coverage mismatch:\n got=%+v\nwant=%+v", label, got, want)
	}
	if !slices.Equal(got.tailMessageIDs, want.tailMessageIDs) || !slices.Equal(got.tailOrdinals, want.tailOrdinals) {
		t.Fatalf("%s canonical tail mismatch:\n got ids=%v ords=%v\nwant ids=%v ords=%v",
			label, got.tailMessageIDs, got.tailOrdinals, want.tailMessageIDs, want.tailOrdinals)
	}
	if len(got.retainedHandles) == 0 {
		t.Fatalf("%s lost retained evidence handles", label)
	}
	for id, wantHandles := range want.retainedHandles {
		gotHandles, ok := got.retainedHandles[id]
		if !ok || !slices.Equal(gotHandles, wantHandles) {
			t.Fatalf("%s retained handles for %s = %v, want %v", label, id, gotHandles, wantHandles)
		}
	}
	if len(want.factTexts) == 0 {
		t.Fatalf("%s baseline has no summary facts", label)
	}
	if !slices.Equal(got.factTexts, want.factTexts) {
		t.Fatalf("%s recovered summary facts = %v, want %v", label, got.factTexts, want.factTexts)
	}
	for _, fact := range want.factTexts {
		if !strings.Contains(got.appliedSummary, fact) {
			t.Fatalf("%s Load->ApplyView summary missing recovered fact %q:\n%s", label, fact, got.appliedSummary)
		}
		if !strings.Contains(got.projectedSummary, fact) {
			t.Fatalf("%s Project summary missing recovered fact %q:\n%s", label, fact, got.projectedSummary)
		}
	}
}

type failOnceStageCompaction struct {
	Compaction
	failRemaining atomic.Int32
	failErr       error
}

func (f *failOnceStageCompaction) StagePendingCompactionEnrichment(ctx context.Context, sessionID string, candidate store.PendingCompactionEnrichment) (bool, error) {
	if f.failRemaining.Add(-1) >= 0 {
		return false, f.failErr
	}
	return f.Compaction.StagePendingCompactionEnrichment(ctx, sessionID, candidate)
}

type stagingRecoveryFixture struct {
	cfg             compaction.CompactionConfig
	pairCount       int
	maxPasses       int
	baselineCalls   int
	baselineOutcome stagingPublicOutcome
}

func buildMultiPassReferencesBaseline(t *testing.T, h *durableHistoryHarness, sessID string, wantThroughOrd int64) {
	t.Helper()
	// Build a real multi-page references_only baseline through ForceCompact
	// without spending synthesis calls yet, so enrichment spans multiple passes
	// under unchanged ChunkMaxPerPass and MaxContinuationSources limits.
	h.svc.SetCompactor(compaction.NewSimpleCompactor(h.cfg, nil))
	defer h.svc.SetCompactor(compaction.NewSimpleCompactor(h.cfg, h.summarizer))
	for step := 0; step < 6; step++ {
		_, err := h.svc.ForceCompact(t.Context(), sessID)
		testutil.FailErr(t, fmt.Sprintf("baseline force compact step %d", step+1), err)
		testutil.FailErr(t, "wait baseline step", h.svc.Runner.WaitContext(t.Context()))
		_, cont, _ := effectiveViewContinuation(t, h.store, sessID)
		if cont.ThroughOrd >= wantThroughOrd {
			return
		}
	}
	_, cont, _ := effectiveViewContinuation(t, h.store, sessID)
	t.Fatalf("baseline ThroughOrd = %d, want >= %d", cont.ThroughOrd, wantThroughOrd)
}

func runUninterruptedBaseline(t *testing.T, cfg compaction.CompactionConfig, pairCount int) stagingRecoveryFixture {
	t.Helper()
	baseDir := t.TempDir()
	baseH := openDurableHistoryHarness(t, baseDir, filepath.Join(baseDir, "baseline.db"), t.TempDir(), cfg, true)
	baseSess, _ := seedMultiPassCompactionSession(t, baseH, pairCount)
	buildMultiPassReferencesBaseline(t, baseH, baseSess.ID, 140)

	maxPasses := 1 + (pairCount*2)/max(1, cfg.ChunkMaxPerPass)
	for pass := 0; pass < maxPasses; pass++ {
		_, cont, _ := effectiveViewContinuation(t, baseH.store, baseSess.ID)
		if cont.Reason == messageview.ContinuationReasonSummarized {
			break
		}
		runPassAndWait(t, baseH.svc, baseSess.ID)
	}
	baselineCalls := baseH.summarizer.synthCalls()
	if baselineCalls <= cfg.ChunkMaxPerPass {
		t.Fatalf("fixture must require multiple passes (>%d calls) with default limits, got %d", cfg.ChunkMaxPerPass, baselineCalls)
	}
	// Reopen once so any staged settlement adopts cleanly on cold open before capturing the public outcome.
	baseH = baseH.reopen(t)
	baselineOutcome := capturePublicOutcome(t, baseH, baseSess.ID, cfg)
	if baselineOutcome.reason != messageview.ContinuationReasonSummarized ||
		baselineOutcome.summaryThroughOrd != baselineOutcome.throughOrd ||
		baselineOutcome.unsummarizedGap != 0 {
		t.Fatalf("baseline did not settle cleanly: %+v", baselineOutcome)
	}
	baseH.close(t)
	return stagingRecoveryFixture{
		cfg:             cfg,
		pairCount:       pairCount,
		maxPasses:       maxPasses,
		baselineCalls:   baselineCalls,
		baselineOutcome: baselineOutcome,
	}
}

func (f stagingRecoveryFixture) prepareHeldBaseline(t *testing.T) (*durableHistoryHarness, string, int, int64) {
	t.Helper()
	dir := t.TempDir()
	h := openDurableHistoryHarness(t, dir, filepath.Join(dir, "store.db"), t.TempDir(), f.cfg, true)
	sess, _ := seedMultiPassCompactionSession(t, h, f.pairCount)
	buildMultiPassReferencesBaseline(t, h, sess.ID, 140)
	// The first summary is adopted at once; only then is there a prefix to hold.
	runPassAndWait(t, h.svc, sess.ID)
	reloadedSess, err := h.store.Sessions.Get(t.Context(), sess.ID)
	testutil.FailErr(t, "reload session", err)
	_, err = h.svc.Load(t.Context(), reloadedSess)
	testutil.FailErr(t, "load to hold active prefix", err)
	_ = h.svc.enrichment.claimDiscretionary(sess.ID, "held-prefix-episode")
	view, cont, _ := effectiveViewContinuation(t, h.store, sess.ID)
	if cont.Reason == messageview.ContinuationReasonSummarized {
		t.Fatalf("fixture settled before staging; need remaining work for staging tests")
	}
	return h, sess.ID, h.summarizer.synthCalls(), view.Continuation.SummaryThroughOrd
}

func (f stagingRecoveryFixture) testInterruptBeforeStaging(t *testing.T) {
	h, sessID, callsBefore, summaryBefore := f.prepareHeldBaseline(t)
	viewBefore, _, _ := effectiveViewContinuation(t, h.store, sessID)

	faulty := &failOnceStageCompaction{
		Compaction: h.store.Compaction,
		failErr:    errors.New("simulated crash before staging commit"),
	}
	faulty.failRemaining.Store(1)
	h.svc.compactionStore = faulty

	runPassAndWait(t, h.svc, sessID)
	uncommittedCalls := h.summarizer.synthCalls() - callsBefore
	if uncommittedCalls == 0 {
		t.Fatal("expected interrupted pass to execute model work before staging failed")
	}
	if _, staged, err := h.store.Compaction.GetPendingCompactionEnrichment(t.Context(), sessID); err != nil || staged {
		t.Fatalf("interrupted uncommitted pass left pending stage: staged=%v err=%v", staged, err)
	}
	viewAfterFail, _, _ := effectiveViewContinuation(t, h.store, sessID)
	if viewAfterFail.Generation != viewBefore.Generation || viewAfterFail.Continuation.SummaryThroughOrd != summaryBefore {
		t.Fatalf("uncommitted pass mutated active view: gen %d->%d summary %d->%d",
			viewBefore.Generation, viewAfterFail.Generation, summaryBefore, viewAfterFail.Continuation.SummaryThroughOrd)
	}

	h = h.reopen(t)
	defer h.close(t)
	for pass := 0; pass < f.maxPasses; pass++ {
		_, cont, _ := effectiveViewContinuation(t, h.store, sessID)
		if cont.Reason == messageview.ContinuationReasonSummarized {
			break
		}
		runPassAndWait(t, h.svc, sessID)
	}
	recoveredCalls := h.summarizer.synthCalls()
	if want := f.baselineCalls - callsBefore; recoveredCalls != want {
		t.Fatalf("recovered calls after uncommitted interrupt = %d, want %d (total incl. uncommitted = %d)",
			recoveredCalls, want, callsBefore+uncommittedCalls+recoveredCalls)
	}
	assertEquivalentPublicOutcome(t, "interrupt_before_staging", capturePublicOutcome(t, h, sessID, f.cfg), f.baselineOutcome)
}

func (f stagingRecoveryFixture) testInterruptAfterStagingUnchanged(t *testing.T) {
	h, sessID, callsBefore, summaryBefore := f.prepareHeldBaseline(t)
	viewBefore, _, _ := effectiveViewContinuation(t, h.store, sessID)

	runPassAndWait(t, h.svc, sessID)
	callsAfterStage := h.summarizer.synthCalls()
	if passCalls := callsAfterStage - callsBefore; passCalls == 0 || passCalls > f.cfg.ChunkMaxPerPass {
		t.Fatalf("staged pass calls = %d, want in [1..%d]", passCalls, f.cfg.ChunkMaxPerPass)
	}
	activeView, stagedCont, pending := effectiveViewContinuation(t, h.store, sessID)
	if activeView.Generation != viewBefore.Generation || pending == nil || pending.Corrupt ||
		pending.SourceGeneration != activeView.Generation || stagedCont.SummaryThroughOrd <= summaryBefore {
		t.Fatalf("unexpected staged state before reopen: gen=%d pending=%+v summary=%d->%d",
			activeView.Generation, pending, summaryBefore, stagedCont.SummaryThroughOrd)
	}

	h = h.reopen(t)
	defer h.close(t)
	for pass := 0; pass < f.maxPasses; pass++ {
		_, cont, _ := effectiveViewContinuation(t, h.store, sessID)
		if cont.Reason == messageview.ContinuationReasonSummarized {
			break
		}
		runPassAndWait(t, h.svc, sessID)
	}
	recoveredCalls := h.summarizer.synthCalls()
	if want := f.baselineCalls - callsAfterStage; recoveredCalls != want {
		t.Fatalf("recovered calls after durable staging = %d, want %d (already staged spent %d, baseline %d)",
			recoveredCalls, want, callsAfterStage, f.baselineCalls)
	}
	runPassAndWait(t, h.svc, sessID)
	if gotCalls := h.summarizer.synthCalls(); gotCalls != recoveredCalls {
		t.Fatalf("quiet same-generation replay spent %d extra calls, want 0", gotCalls-recoveredCalls)
	}
	assertEquivalentPublicOutcome(t, "interrupt_after_durable_staging_unchanged", capturePublicOutcome(t, h, sessID, f.cfg), f.baselineOutcome)
}

func postReopenCanonicalRows() []api.Message {
	rows := make([]api.Message, 0, 60)
	for i := range 52 {
		rows = append(rows, api.Message{
			ID:      fmt.Sprintf("post-reopen-pressure-%02d", i),
			Role:    api.MessageRoleAssistant,
			Content: fmt.Sprintf("Post-reopen analysis %02d: %s", i, strings.Repeat("new canonical evidence ", 210)),
		})
	}
	for i := range 8 {
		rows = append(rows, api.Message{
			ID:      fmt.Sprintf("post-reopen-tail-%02d", i),
			Role:    api.MessageRoleAssistant,
			Content: fmt.Sprintf("post-reopen tail note %02d", i),
		})
	}
	return rows
}

func (f stagingRecoveryFixture) testInterruptAfterStagingNewCanonicalRows(t *testing.T) {
	newRows := postReopenCanonicalRows()

	// Uninterrupted equivalent control with the same appended rows after the same two passes.
	ctrlDir := t.TempDir()
	ctrlH := openDurableHistoryHarness(t, ctrlDir, filepath.Join(ctrlDir, "ctrl.db"), t.TempDir(), f.cfg, true)
	ctrlSess, _ := seedMultiPassCompactionSession(t, ctrlH, f.pairCount)
	buildMultiPassReferencesBaseline(t, ctrlH, ctrlSess.ID, 140)
	runPassAndWait(t, ctrlH.svc, ctrlSess.ID)
	runPassAndWait(t, ctrlH.svc, ctrlSess.ID)
	testutil.FailErr(t, "append equivalent control rows", ctrlH.store.Transcript.AppendMessages(t.Context(), ctrlSess.ID, newRows...))
	for pass := 0; pass < f.maxPasses; pass++ {
		runPassAndWait(t, ctrlH.svc, ctrlSess.ID)
		_, cont, _ := effectiveViewContinuation(t, ctrlH.store, ctrlSess.ID)
		if cont.Reason == messageview.ContinuationReasonSummarized {
			break
		}
	}
	ctrlCalls := ctrlH.summarizer.synthCalls()
	ctrlH = ctrlH.reopen(t)
	ctrlOutcome := capturePublicOutcome(t, ctrlH, ctrlSess.ID, f.cfg)
	ctrlH.close(t)

	// Interrupted path: stage the second pass behind the held prefix, reopen, append the same rows, and recover.
	h, sessID, _, summaryBefore := f.prepareHeldBaseline(t)
	runPassAndWait(t, h.svc, sessID)
	callsAfterStage := h.summarizer.synthCalls()
	_, stagedCont, pending := effectiveViewContinuation(t, h.store, sessID)
	if pending == nil || stagedCont.SummaryThroughOrd <= summaryBefore {
		t.Fatalf("expected durable staged progress before reopen, got pending=%+v", pending)
	}
	stagedThroughOrd := stagedCont.ThroughOrd

	h = h.reopen(t)
	defer h.close(t)
	testutil.FailErr(t, "append new canonical rows after reopen", h.store.Transcript.AppendMessages(t.Context(), sessID, newRows...))
	allCanonical, err := h.store.Transcript.GetMessages(t.Context(), sessID)
	testutil.FailErr(t, "read canonical rows after append", err)
	appendedByID := make(map[string]api.Message, len(newRows))
	for _, r := range newRows {
		appendedByID[r.ID] = r
	}
	var appendedCanonical []api.Message
	for _, msg := range allCanonical {
		if _, ok := appendedByID[msg.ID]; ok {
			appendedCanonical = append(appendedCanonical, msg)
		}
	}

	var prevSummary int64
	for pass := 0; pass < f.maxPasses; pass++ {
		runPassAndWait(t, h.svc, sessID)
		_, cont, _ := effectiveViewContinuation(t, h.store, sessID)
		if pass == 0 && cont.SummaryThroughOrd < stagedCont.SummaryThroughOrd {
			t.Fatalf("pressure append retreated summary watermark: staged %d -> %d", stagedCont.SummaryThroughOrd, cont.SummaryThroughOrd)
		}
		if pass > 0 && cont.SummaryThroughOrd <= prevSummary && cont.Reason != messageview.ContinuationReasonSummarized {
			t.Fatalf("pass %d made no coverage progress: summary %d -> %d reason=%q", pass, prevSummary, cont.SummaryThroughOrd, cont.Reason)
		}
		prevSummary = cont.SummaryThroughOrd
		if cont.Reason == messageview.ContinuationReasonSummarized {
			break
		}
	}
	if gotTotal := callsAfterStage + h.summarizer.synthCalls(); gotTotal > ctrlCalls {
		t.Fatalf("reopen with new canonical rows spent %d total synthesis calls, exceeding equivalent uninterrupted control %d", gotTotal, ctrlCalls)
	}
	got := capturePublicOutcome(t, h, sessID, f.cfg)
	if got.throughOrd <= stagedThroughOrd {
		t.Fatalf("pressure append did not cross compaction boundary: through_ord %d -> %d", stagedThroughOrd, got.throughOrd)
	}
	if got.reason != messageview.ContinuationReasonSummarized || got.summaryThroughOrd != got.throughOrd || got.unsummarizedGap != 0 {
		t.Fatalf("compacted coverage did not settle cleanly: %+v", got)
	}
	assertEquivalentPublicOutcome(t, "interrupt_after_durable_staging_new_canonical_rows", got, ctrlOutcome)

	// Distinguish legitimately compacted rows (covered by continuation) from
	// retained suffix rows (present in order and represented once in tail).
	var wantRetainedSuffix []string
	for _, msg := range appendedCanonical {
		if msg.Ord > got.throughOrd {
			wantRetainedSuffix = append(wantRetainedSuffix, msg.ID)
		}
	}
	if len(wantRetainedSuffix) == 0 {
		t.Fatal("expected non-empty retained suffix after pressure append")
	}
	if len(got.tailMessageIDs) < len(wantRetainedSuffix) ||
		!slices.Equal(got.tailMessageIDs[len(got.tailMessageIDs)-len(wantRetainedSuffix):], wantRetainedSuffix) {
		t.Fatalf("retained appended suffix mismatch:\n got tail=%v\nwant suffix=%v", got.tailMessageIDs, wantRetainedSuffix)
	}
}

func (f stagingRecoveryFixture) testInterruptAfterStagingCompetingPublication(t *testing.T) {
	h, sessID, _, _ := f.prepareHeldBaseline(t)
	runPassAndWait(t, h.svc, sessID)
	activeBefore, _, pending := effectiveViewContinuation(t, h.store, sessID)
	if pending == nil || pending.SourceGeneration != activeBefore.Generation {
		t.Fatalf("expected durable pending stage before competing publication, got %+v", pending)
	}

	h = h.reopen(t)
	defer h.close(t)
	competingGen := activeBefore.Generation + 1
	competingCont := messageview.CloneContinuation(activeBefore.Continuation)
	competingCont.SummaryThroughOrd = activeBefore.Continuation.ThroughOrd
	competingCont.UnsummarizedGapOrd = 0
	competingCont.Reason = messageview.ContinuationReasonSummarized
	competingCont.Summary.Facts = []messageview.ContinuationSummaryItem{{
		Text:     "Competing publication settled fact",
		PageID:   99,
		StartOrd: 1,
		EndOrd:   activeBefore.Continuation.ThroughOrd,
	}}
	competingView := *activeBefore
	competingView.Generation = competingGen
	competingView.Continuation = competingCont
	testutil.FailErr(t, "publish competing generation", h.store.Compaction.PutCompactionView(t.Context(), sessID, competingView))

	if _, stillStaged, err := h.store.Compaction.GetPendingCompactionEnrichment(t.Context(), sessID); err != nil || stillStaged {
		t.Fatalf("competing publication left stale pending stage: staged=%v err=%v", stillStaged, err)
	}
	runPassAndWait(t, h.svc, sessID)
	if gotCalls := h.summarizer.synthCalls(); gotCalls != 0 {
		t.Fatalf("competing settled view spent %d unexpected synthesis calls", gotCalls)
	}
	got := capturePublicOutcome(t, h, sessID, f.cfg)
	if got.generation != competingGen || got.reason != messageview.ContinuationReasonSummarized {
		t.Fatalf("stale staging replaced competing generation: got gen=%d reason=%q, want gen=%d",
			got.generation, got.reason, competingGen)
	}
	const wantCompetingFact = "Competing publication settled fact"
	if !slices.Contains(got.factTexts, wantCompetingFact) {
		t.Fatalf("competing publication fact missing from continuation: got=%v", got.factTexts)
	}
	if !strings.Contains(got.appliedSummary, wantCompetingFact) || !strings.Contains(got.projectedSummary, wantCompetingFact) {
		t.Fatalf("competing publication fact missing from rendered continuation:\napplied=%s\nprojected=%s",
			got.appliedSummary, got.projectedSummary)
	}
}

func (f stagingRecoveryFixture) testInterruptAfterAdoption(t *testing.T) {
	h, sessID, _, _ := f.prepareHeldBaseline(t)
	for pass := 0; pass < f.maxPasses; pass++ {
		_, cont, _ := effectiveViewContinuation(t, h.store, sessID)
		if cont.Reason == messageview.ContinuationReasonSummarized {
			break
		}
		runPassAndWait(t, h.svc, sessID)
	}
	h = h.reopen(t)
	sessAfterAdopt, err := h.store.Sessions.Get(t.Context(), sessID)
	testutil.FailErr(t, "get session for adoption", err)
	_, err = h.svc.Load(t.Context(), sessAfterAdopt)
	testutil.FailErr(t, "cold open adopt", err)
	adoptedGen := sessAfterAdopt.CompactionGeneration
	if _, staged, err := h.store.Compaction.GetPendingCompactionEnrichment(t.Context(), sessID); err != nil || staged {
		t.Fatalf("pending stage remained after adoption: staged=%v err=%v", staged, err)
	}

	h = h.reopen(t)
	defer h.close(t)
	runPassAndWait(t, h.svc, sessID)
	if gotCalls := h.summarizer.synthCalls(); gotCalls != 0 {
		t.Fatalf("reopen after adoption spent %d extra synthesis calls, want 0", gotCalls)
	}
	got := capturePublicOutcome(t, h, sessID, f.cfg)
	if got.generation != adoptedGen {
		t.Fatalf("reopen after adoption changed generation from %d to %d", adoptedGen, got.generation)
	}
	assertEquivalentPublicOutcome(t, "interrupt_after_adoption", got, f.baselineOutcome)
}

// TestCompactionStagingRecoveryAcrossInterruptsAndReopen verifies the full
// staged-progress lifecycle across interrupts before staging, after durable
// staging (with unchanged inputs, new canonical rows, and competing
// publication), and after adoption, comparing recovered public outcomes,
// model calls, and persisted generations against an uninterrupted baseline.
func TestCompactionStagingRecoveryAcrossInterruptsAndReopen(t *testing.T) {
	fixture := runUninterruptedBaseline(t, compaction.DefaultCompactionConfig(), 100)
	t.Run("interrupt_before_staging_retries_after_reopen", fixture.testInterruptBeforeStaging)
	t.Run("interrupt_after_durable_staging_reopen_unchanged", fixture.testInterruptAfterStagingUnchanged)
	t.Run("interrupt_after_durable_staging_reopen_new_canonical_rows", fixture.testInterruptAfterStagingNewCanonicalRows)
	t.Run("interrupt_after_durable_staging_reopen_competing_publication", fixture.testInterruptAfterStagingCompetingPublication)
	t.Run("interrupt_after_adoption", fixture.testInterruptAfterAdoption)
}
