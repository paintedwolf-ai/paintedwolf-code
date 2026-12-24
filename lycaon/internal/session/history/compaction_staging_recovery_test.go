package history

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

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
		call := s.synth
		hook := s.onSynth
		s.mu.Unlock()
		if hook != nil {
			if err := hook(call); err != nil {
				return "", err
			}
		}
		return llmtest.SummaryJSON(fmt.Sprintf("%s page %d.", s.inner.Text, call))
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
}

type durableHistoryHarness struct {
	dataDir    string
	dbPath     string
	projectDir string
	sqlDB      *sql.DB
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
	h.svc.Wait()
	testutil.FailErr(t, "wait synthesis before close", h.svc.Runner.WaitContext(t.Context()))
	testutil.FailErr(t, "close sqlite db", h.sqlDB.Close())
}

func (h *durableHistoryHarness) reopen(t *testing.T) *durableHistoryHarness {
	t.Helper()
	h.close(t)
	return openDurableHistoryHarness(t, h.dataDir, h.dbPath, h.projectDir, h.cfg, false)
}

func seedMultiPassCompactionSession(t *testing.T, h *durableHistoryHarness, pairCount int) (*api.Session, []api.Message) {
	t.Helper()
	ctx := t.Context()
	sess, err := h.store.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create staging recovery session", err)

	var msgs []api.Message
	exitZero := 0
	for i := 1; i <= pairCount; i++ {
		callID := fmt.Sprintf("vf06-call-%03d", i)
		handles := []string{
			fmt.Sprintf("command#vf06-handle-%03d", i),
			fmt.Sprintf("read#vf06-handle-%03d", i),
		}
		msgs = append(msgs,
			api.Message{
				ID:        fmt.Sprintf("vf06-asst-%03d", i),
				Role:      api.MessageRoleAssistant,
				Content:   fmt.Sprintf("Step %03d observation: %s", i, strings.Repeat("module boundary detail ", 150)),
				ToolCalls: []api.ToolCall{{ID: callID, Name: "command", Args: map[string]any{"command": fmt.Sprintf("cat pkg/mod_%03d.go", i)}}},
			},
			api.Message{
				ID:              fmt.Sprintf("vf06-tool-%03d", i),
				Role:            api.MessageRoleTool,
				EvidenceHandles: handles,
				ToolResult: &api.ToolResult{
					ToolCallID:     callID,
					Tool:           "command",
					Outcome:        api.ToolResultOutcomeCompleted,
					Content:        fmt.Sprintf("Tool %03d output: %s", i, strings.Repeat("verified line ", 200)),
					Invocation:     &api.InvocationReceipt{ID: fmt.Sprintf("vf06-rcpt-%03d", i), ToolCallID: callID, Tool: "command", Invoked: true, Status: "completed", SourceVerdict: "passed"},
					CommandProgram: &api.CommandProgramReceipt{ID: fmt.Sprintf("vf06-prog-%03d", i), ParentReceiptID: fmt.Sprintf("vf06-rcpt-%03d", i), State: "completed", StatusCode: &exitZero},
				},
			},
		)
	}
	msgs = append(msgs, api.Message{
		ID:      "vf06-current-request",
		Role:    api.MessageRoleUser,
		Content: "Continue verification after compaction recovery.",
	})
	testutil.FailErr(t, "append multi-pass history", h.store.Transcript.AppendMessages(ctx, sess.ID, msgs...))
	canonical, err := h.store.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "read canonical messages", err)
	return sess, canonical
}

func runPassAndWait(t *testing.T, svc *Service, sessionID string) {
	t.Helper()
	svc.runBackgroundCompaction(t.Context(), sessionID)
	svc.Wait()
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
	loaded, err := h.svc.Load(ctx, sess)
	testutil.FailErr(t, "load session for outcome", err)
	applied := h.svc.ApplyView(ctx, sess, loaded)

	view, ok, err := h.store.Compaction.GetCompactionView(ctx, sessionID)
	testutil.FailErr(t, "read view for outcome", err)
	if !ok || view == nil || view.Continuation == nil {
		t.Fatalf("missing active view/continuation in public outcome: ok=%v", ok)
	}
	cont := view.Continuation
	if len(cont.Sources) > cfg.MaxContinuationSources {
		t.Fatalf("continuation sources = %d, exceeds limit %d", len(cont.Sources), cfg.MaxContinuationSources)
	}

	// Verify ordered canonical tail rows represented once without holes or duplicates.
	seenIDs := make(map[string]bool, len(applied))
	summaryCount := 0
	var tailIDs []string
	var tailOrds []int64
	var lastOrd int64
	for _, msg := range applied {
		if messageview.IsCompactionSummary(msg.ContentParts) {
			summaryCount++
			continue
		}
		if msg.ID != "" {
			if seenIDs[msg.ID] {
				t.Fatalf("duplicate canonical message %q in public outcome", msg.ID)
			}
			seenIDs[msg.ID] = true
		}
		if msg.Ord > 0 {
			if msg.Ord <= lastOrd {
				t.Fatalf("out-of-order canonical ordinal %d after %d in public outcome", msg.Ord, lastOrd)
			}
			lastOrd = msg.Ord
			tailIDs = append(tailIDs, msg.ID)
			tailOrds = append(tailOrds, msg.Ord)
		}
	}
	if summaryCount != 1 {
		t.Fatalf("compaction summary count in public outcome = %d, want 1", summaryCount)
	}

	retainedHandles := make(map[string][]string)
	for _, src := range cont.Sources {
		if len(src.Handles) > 0 {
			retainedHandles[src.MessageID] = append([]string(nil), src.Handles...)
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
	}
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

// TestCompactionStagingRecoveryAcrossInterruptsAndReopen verifies the full
// staged-progress lifecycle across interrupts before staging, after durable
// staging (with unchanged inputs, new canonical rows, and competing
// publication), and after adoption, comparing recovered public outcomes,
// model calls, and persisted generations against an uninterrupted baseline.
func TestCompactionStagingRecoveryAcrossInterruptsAndReopen(t *testing.T) {
	// Keep call and source limits unchanged from bundled defaults.
	cfg := compaction.DefaultCompactionConfig()
	const pairCount = 60

	// 1. Uninterrupted baseline run on real temporary SQLite storage.
	baseDir := t.TempDir()
	baseH := openDurableHistoryHarness(t, baseDir, filepath.Join(baseDir, "baseline.db"), t.TempDir(), cfg, true)
	baseSess, _ := seedMultiPassCompactionSession(t, baseH, pairCount)
	_, err := baseH.svc.ForceCompact(t.Context(), baseSess.ID)
	testutil.FailErr(t, "baseline force compact", err)
	baseH.svc.Wait()
	testutil.FailErr(t, "baseline wait initial synthesis", baseH.svc.Runner.WaitContext(t.Context()))

	for pass := 0; pass < 16; pass++ {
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
	baselineOutcome := capturePublicOutcome(t, baseH, baseSess.ID, cfg)
	if baselineOutcome.reason != messageview.ContinuationReasonSummarized ||
		baselineOutcome.summaryThroughOrd != baselineOutcome.throughOrd ||
		baselineOutcome.unsummarizedGap != 0 {
		t.Fatalf("baseline did not settle cleanly: %+v", baselineOutcome)
	}
	baseH.close(t)

	// Helper to prepare a session right after baseline ForceCompact (gen 1)
	// with active prefix held and discretionary budget spent, ready to stage.
	prepareHeldBaseline := func(t *testing.T) (*durableHistoryHarness, string, int, int64) {
		t.Helper()
		dir := t.TempDir()
		h := openDurableHistoryHarness(t, dir, filepath.Join(dir, "store.db"), t.TempDir(), cfg, true)
		sess, _ := seedMultiPassCompactionSession(t, h, pairCount)
		// Run baseline ForceCompact to establish gen 1 + Pass 1 enrichment.
		_, err := h.svc.ForceCompact(t.Context(), sess.ID)
		testutil.FailErr(t, "force compact", err)
		h.svc.Wait()
		testutil.FailErr(t, "wait initial synthesis", h.svc.Runner.WaitContext(t.Context()))
		callsAfterInitial := h.summarizer.synthCalls()
		if callsAfterInitial == 0 || callsAfterInitial > cfg.ChunkMaxPerPass {
			t.Fatalf("initial synthesis calls = %d, want in [1..%d]", callsAfterInitial, cfg.ChunkMaxPerPass)
		}
		// Establish active rendered prefix and spend discretionary adoption so
		// the next synthesis pass stages durably without promoting.
		reloadedSess, err := h.store.Sessions.Get(t.Context(), sess.ID)
		testutil.FailErr(t, "reload session", err)
		_, err = h.svc.Load(t.Context(), reloadedSess)
		testutil.FailErr(t, "load to hold active prefix", err)
		_ = h.svc.enrichment.claimDiscretionary(sess.ID, "held-prefix-episode")
		view, cont, _ := effectiveViewContinuation(t, h.store, sess.ID)
		if cont.Reason == messageview.ContinuationReasonSummarized {
			t.Fatalf("fixture settled on first pass; need remaining work for staging tests")
		}
		return h, sess.ID, callsAfterInitial, view.Continuation.SummaryThroughOrd
	}

	t.Run("interrupt_before_staging_retries_after_reopen", func(t *testing.T) {
		h, sessID, callsBefore, summaryBefore := prepareHeldBaseline(t)
		viewBefore, _, _ := effectiveViewContinuation(t, h.store, sessID)

		// Inject a failure at the store boundary before durable staging commits.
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

		// Reopen from temporary SQLite storage and retry to completion.
		h = h.reopen(t)
		defer h.close(t)
		for pass := 0; pass < 16; pass++ {
			_, cont, _ := effectiveViewContinuation(t, h.store, sessID)
			if cont.Reason == messageview.ContinuationReasonSummarized {
				break
			}
			runPassAndWait(t, h.svc, sessID)
		}
		recoveredCalls := h.summarizer.synthCalls()
		wantRecoveredCalls := baselineCalls - callsBefore
		if recoveredCalls != wantRecoveredCalls {
			t.Fatalf("recovered calls after uncommitted interrupt = %d, want %d (total incl. uncommitted = %d)",
				recoveredCalls, wantRecoveredCalls, callsBefore+uncommittedCalls+recoveredCalls)
		}
		got := capturePublicOutcome(t, h, sessID, cfg)
		assertEquivalentPublicOutcome(t, "interrupt_before_staging", got, baselineOutcome)
	})

	t.Run("interrupt_after_durable_staging_reopen_unchanged", func(t *testing.T) {
		h, sessID, callsBefore, summaryBefore := prepareHeldBaseline(t)
		viewBefore, _, _ := effectiveViewContinuation(t, h.store, sessID)

		// Run one bounded pass behind the held prefix: must stage durably without advancing active generation.
		runPassAndWait(t, h.svc, sessID)
		callsAfterStage := h.summarizer.synthCalls()
		passCalls := callsAfterStage - callsBefore
		if passCalls == 0 || passCalls > cfg.ChunkMaxPerPass {
			t.Fatalf("staged pass calls = %d, want in [1..%d]", passCalls, cfg.ChunkMaxPerPass)
		}
		activeView, stagedCont, pending := effectiveViewContinuation(t, h.store, sessID)
		if activeView.Generation != viewBefore.Generation {
			t.Fatalf("active generation churned while prefix held: got %d, want %d", activeView.Generation, viewBefore.Generation)
		}
		if pending == nil || pending.Corrupt || pending.SourceGeneration != activeView.Generation {
			t.Fatalf("expected valid durable pending stage on gen %d, got %+v", activeView.Generation, pending)
		}
		if stagedCont.SummaryThroughOrd <= summaryBefore {
			t.Fatalf("staged pass did not advance proven coverage: %d -> %d", summaryBefore, stagedCont.SummaryThroughOrd)
		}

		// Simulate crash/reopen against the same temporary SQLite database.
		h = h.reopen(t)
		defer h.close(t)

		// Same-generation replay must resume from proven staged coverage without
		// spending additional model calls on already-staged rows.
		for pass := 0; pass < 16; pass++ {
			_, cont, _ := effectiveViewContinuation(t, h.store, sessID)
			if cont.Reason == messageview.ContinuationReasonSummarized {
				break
			}
			runPassAndWait(t, h.svc, sessID)
		}
		recoveredCalls := h.summarizer.synthCalls()
		wantRecoveredCalls := baselineCalls - callsAfterStage
		if recoveredCalls != wantRecoveredCalls {
			t.Fatalf("recovered calls after durable staging = %d, want %d (already staged spent %d, baseline %d)",
				recoveredCalls, wantRecoveredCalls, callsAfterStage, baselineCalls)
		}

		// A quiet same-generation replay after settlement spends 0 additional calls.
		runPassAndWait(t, h.svc, sessID)
		if gotCalls := h.summarizer.synthCalls(); gotCalls != recoveredCalls {
			t.Fatalf("quiet same-generation replay spent %d extra calls, want 0", gotCalls-recoveredCalls)
		}

		got := capturePublicOutcome(t, h, sessID, cfg)
		assertEquivalentPublicOutcome(t, "interrupt_after_durable_staging_unchanged", got, baselineOutcome)
	})

	t.Run("interrupt_after_durable_staging_reopen_new_canonical_rows", func(t *testing.T) {
		h, sessID, _, summaryBefore := prepareHeldBaseline(t)
		runPassAndWait(t, h.svc, sessID)
		callsAfterStage := h.summarizer.synthCalls()
		_, stagedCont, pending := effectiveViewContinuation(t, h.store, sessID)
		if pending == nil || stagedCont.SummaryThroughOrd <= summaryBefore {
			t.Fatalf("expected durable staged progress before reopen, got pending=%+v", pending)
		}
		stagedOrd := stagedCont.SummaryThroughOrd

		// Reopen with new canonical rows appended (including an oversized row so
		// background compaction publishes a new generation directly).
		h = h.reopen(t)
		defer h.close(t)
		var newRows []api.Message
		newRows = append(newRows, api.Message{
			ID:      "vf06-post-reopen-oversized",
			Role:    api.MessageRoleAssistant,
			Content: "Post-reopen analysis: " + strings.Repeat("new canonical evidence ", 420),
		})
		for i := range 18 {
			newRows = append(newRows, api.Message{
				ID:      fmt.Sprintf("vf06-post-reopen-tail-%02d", i),
				Role:    api.MessageRoleAssistant,
				Content: fmt.Sprintf("post-reopen tail note %02d", i),
			})
		}
		testutil.FailErr(t, "append new canonical rows after reopen", h.store.Transcript.AppendMessages(t.Context(), sessID, newRows...))

		// Run background compaction without cold-open Load first: compaction.go
		// must preserve proven staged coverage across the new generation.
		for pass := 0; pass < 16; pass++ {
			runPassAndWait(t, h.svc, sessID)
			_, cont, _ := effectiveViewContinuation(t, h.store, sessID)
			if cont.SummaryThroughOrd < stagedOrd {
				t.Fatalf("pass %d regressed below proven staged coverage %d: got %d", pass, stagedOrd, cont.SummaryThroughOrd)
			}
			if cont.Reason == messageview.ContinuationReasonSummarized {
				break
			}
		}
		recoveredSynthCalls := h.summarizer.synthCalls()
		wantRemaining := baselineCalls - callsAfterStage
		if recoveredSynthCalls > wantRemaining {
			t.Fatalf("reopen with new canonical rows re-summarized staged coverage: got %d synth calls, want <= %d",
				recoveredSynthCalls, wantRemaining)
		}
		got := capturePublicOutcome(t, h, sessID, cfg)
		if got.reason != messageview.ContinuationReasonSummarized || got.summaryThroughOrd != got.throughOrd || got.unsummarizedGap != 0 {
			t.Fatalf("reopen with new canonical rows did not settle cleanly: %+v", got)
		}
		if !slices.Contains(got.tailMessageIDs, "vf06-post-reopen-tail-17") {
			t.Fatalf("new canonical tail row missing from public outcome: %v", got.tailMessageIDs)
		}
	})

	t.Run("interrupt_after_durable_staging_reopen_competing_publication", func(t *testing.T) {
		h, sessID, _, _ := prepareHeldBaseline(t)
		runPassAndWait(t, h.svc, sessID)
		activeBefore, _, pending := effectiveViewContinuation(t, h.store, sessID)
		if pending == nil || pending.SourceGeneration != activeBefore.Generation {
			t.Fatalf("expected durable pending stage before competing publication, got %+v", pending)
		}

		// Reopen and publish a competing newer generation.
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
		got := capturePublicOutcome(t, h, sessID, cfg)
		if got.generation != competingGen || got.reason != messageview.ContinuationReasonSummarized {
			t.Fatalf("stale staging replaced competing generation: got gen=%d reason=%q, want gen=%d",
				got.generation, got.reason, competingGen)
		}
	})

	t.Run("interrupt_after_adoption", func(t *testing.T) {
		h, sessID, _, _ := prepareHeldBaseline(t)
		// Run until all remaining synthesis is staged/settled.
		for pass := 0; pass < 16; pass++ {
			_, cont, _ := effectiveViewContinuation(t, h.store, sessID)
			if cont.Reason == messageview.ContinuationReasonSummarized {
				break
			}
			runPassAndWait(t, h.svc, sessID)
		}
		// Adopt via cold-open on a fresh Service, then close and reopen again.
		h = h.reopen(t)
		sessAfterAdopt, err := h.store.Sessions.Get(t.Context(), sessID)
		testutil.FailErr(t, "get session for adoption", err)
		_, err = h.svc.Load(t.Context(), sessAfterAdopt)
		testutil.FailErr(t, "cold open adopt", err)
		adoptedGen := sessAfterAdopt.CompactionGeneration
		if _, staged, err := h.store.Compaction.GetPendingCompactionEnrichment(t.Context(), sessID); err != nil || staged {
			t.Fatalf("pending stage remained after adoption: staged=%v err=%v", staged, err)
		}

		// Interrupt after adoption: close and reopen again.
		h = h.reopen(t)
		defer h.close(t)
		runPassAndWait(t, h.svc, sessID)
		if gotCalls := h.summarizer.synthCalls(); gotCalls != 0 {
			t.Fatalf("reopen after adoption spent %d extra synthesis calls, want 0", gotCalls)
		}
		got := capturePublicOutcome(t, h, sessID, cfg)
		if got.generation != adoptedGen {
			t.Fatalf("reopen after adoption changed generation from %d to %d", adoptedGen, got.generation)
		}
		assertEquivalentPublicOutcome(t, "interrupt_after_adoption", got, baselineOutcome)
	})
}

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

// TestCompactionCompetingWritersAtStoreBoundaryBothOrders delays a writer at
// the existing store boundary while a second writer advances the generation,
// releasing in both valid orders under race detection.
func TestCompactionCompetingWritersAtStoreBoundaryBothOrders(t *testing.T) {
	cfg := compaction.DefaultCompactionConfig()

	seedRaceSession := func(t *testing.T) (*durableHistoryHarness, *api.Session, []api.Message, *store.CompactionView) {
		t.Helper()
		dir := t.TempDir()
		h := openDurableHistoryHarness(t, dir, filepath.Join(dir, "race.db"), t.TempDir(), cfg, true)
		t.Cleanup(func() { h.close(t) })
		sess, err := h.store.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create race session", err)
		canonical := seedTurn(t, h.store, sess.ID, 6, "competing writer observation")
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
				ContentParts: []api.MessageContentPart{{Content: text, Source: "compaction_summary"}},
			}},
		}
		testutil.FailErr(t, "publish gen 1 baseline", h.store.Compaction.PutCompactionView(t.Context(), sess.ID, baseline))
		sess, err = h.store.Sessions.Get(t.Context(), sess.ID)
		testutil.FailErr(t, "reload race session", err)
		// Establish active rendered prefix and spend discretionary adoption.
		_, err = h.svc.Load(t.Context(), sess)
		testutil.FailErr(t, "load to hold prefix", err)
		_ = h.svc.enrichment.claimDiscretionary(sess.ID, "prior-episode")
		view, ok, err := h.store.Compaction.GetCompactionView(t.Context(), sess.ID)
		testutil.FailErr(t, "read gen 1 baseline", err)
		if !ok {
			t.Fatal("missing gen 1 baseline")
		}
		return h, sess, canonical, view
	}

	makeCompetingGen2 := func(view1 *store.CompactionView, label string) store.CompactionView {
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

	t.Run("stage_boundary_second_writer_wins_first", func(t *testing.T) {
		h, sess, canonical, view1 := seedRaceSession(t)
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

		// Second writer advances generation to gen 2 while Writer A is paused at the store boundary.
		competing := makeCompetingGen2(view1, "Competing writer B gen 2 fact")
		testutil.FailErr(t, "writer B advance generation", h.store.Compaction.PutCompactionView(t.Context(), sess.ID, competing))

		// Release delayed Writer A.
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
	})

	t.Run("stage_boundary_delayed_writer_commits_first", func(t *testing.T) {
		h, sess, canonical, view1 := seedRaceSession(t)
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

		// Release Writer A first so it commits its durable stage on gen 1.
		close(barrier.stageRelease)
		<-doneA
		if barrier.stageResult.Load() != 1 {
			t.Fatalf("writer A should have staged on gen 1, result=%d", barrier.stageResult.Load())
		}
		if pending, staged, err := h.store.Compaction.GetPendingCompactionEnrichment(t.Context(), sess.ID); err != nil || !staged || pending.SourceGeneration != 1 {
			t.Fatalf("expected gen 1 pending stage after writer A, got staged=%v pending=%+v err=%v", staged, pending, err)
		}

		// Now Writer B advances generation to gen 2, cleanly superseding gen 1's stage.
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
	})

	t.Run("promote_boundary_both_orders", func(t *testing.T) {
		for _, secondWriterFirst := range []bool{true, false} {
			name := "promote_first"
			if secondWriterFirst {
				name = "competing_put_first"
			}
			t.Run(name, func(t *testing.T) {
				h, sess, canonical, view1 := seedRaceSession(t)
				// Stage a valid enrichment on gen 1 first.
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

				// Fresh cold-open Service will adopt via PromotePendingCompactionEnrichment.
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
				} else {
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
			})
		}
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

	sess, err := h.store.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	canonical := seedTurn(t, h.store, sess.ID, 4, "invalid pending test observation")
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
	testutil.FailErr(t, "publish gen 1 baseline", h.store.Compaction.PutCompactionView(t.Context(), sess.ID, store.CompactionView{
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
			ContentParts: []api.MessageContentPart{{Content: text, Source: "compaction_summary"}},
		}},
	}))

	// 1. Seed corrupt pending payload through SQLite store table.
	_, err = h.sqlDB.ExecContext(t.Context(), `INSERT INTO pending_compaction_enrichments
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

	// 2. Seed corrupt pending row again and verify background continueSynthesis
	// ignores it, synthesizes cleanly from active view, and replaces it.
	_, err = h.sqlDB.ExecContext(t.Context(), `INSERT INTO pending_compaction_enrichments
		(session_id, source_generation, episode_id, chunk_revision, covered_through_ord, covered_through_message_id, source_seq, view_json, tokens_before, tokens_after, created_at)
		VALUES (?, 1, 'ep:1:corrupt2', 99, ?, ?, ?, '{malformed-json', 100, 50, '2026-01-01T00:00:00Z')`,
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
