package wiring

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func pendingContinuationSources(c *messageview.Continuation) map[string]bool {
	ids := map[string]bool{}
	if c == nil {
		return ids
	}
	for _, source := range c.Sources {
		if source.IsPendingReference() {
			ids[source.MessageID] = true
		}
	}
	return ids
}

func seedReplayLongHistory(t *testing.T, h *Harness, ownerCtx context.Context, sessionID, prefix string, pairs int, override func([]wire.Message)) {
	t.Helper()
	var longHistory []wire.Message
	exitZero := 0
	for i := 1; i <= pairs; i++ {
		callID := fmt.Sprintf("%s-call-%d", prefix, i)
		handles := []string{
			fmt.Sprintf("command#module-subsystem-boundary-verification-%d", 10+i),
			fmt.Sprintf("read#module-subsystem-boundary-verification-%d", 10+i),
		}
		cmdText := fmt.Sprintf("cat pkg/subsystem_%02d/boundary_contract_%02d.go && stat pkg/subsystem_%02d/manifest_verification_%02d.go && wc -l pkg/subsystem_%02d/projection_dispatch_%02d.go", i, i, i, i, i, i)
		longHistory = append(longHistory,
			wire.Message{
				ID:        fmt.Sprintf("%s-asst-%d", prefix, i),
				Role:      wire.MessageRoleAssistant,
				Content:   fmt.Sprintf("Step %d inspection notes: %s", i, strings.Repeat("verified module boundary ", 160)),
				ToolCalls: []wire.ToolCall{{ID: callID, Name: "command", Args: map[string]any{"command": cmdText}}},
			},
			wire.Message{
				ID:              fmt.Sprintf("%s-tool-%d", prefix, i),
				Role:            wire.MessageRoleTool,
				EvidenceHandles: handles,
				ToolResult: &wire.ToolResult{
					ToolCallID:     callID,
					Tool:           "command",
					Outcome:        wire.ToolResultOutcomeCompleted,
					Content:        fmt.Sprintf("File %d body: %s", i, strings.Repeat("package detail ", 240)),
					Invocation:     &wire.InvocationReceipt{ID: fmt.Sprintf("%s-rcpt-%d", prefix, i), ToolCallID: callID, Tool: "command", Invoked: true, Status: "completed", SourceVerdict: "passed"},
					CommandProgram: &wire.CommandProgramReceipt{ID: fmt.Sprintf("%s-prog-%d", prefix, i), ParentReceiptID: fmt.Sprintf("%s-rcpt-%d", prefix, i), State: "completed", StatusCode: &exitZero},
				},
			},
		)
	}
	if override != nil {
		override(longHistory)
	}
	testutil.FailErr(t, "append long history", h.Store.Transcript.AppendMessages(ownerCtx, sessionID, longHistory...))
}

type stagedReplaySummarizer struct {
	synthCalls atomic.Int32
}

func (s *stagedReplaySummarizer) Summarize(ctx context.Context, _, _ string, _ int) (string, error) {
	if compaction.SummaryFormatRequested(ctx) {
		call := s.synthCalls.Add(1)
		return llmtest.SummaryJSON(fmt.Sprintf("Deterministic staged replay observation page %d.", call))
	}
	return "Short chunk summary", nil
}

func buildReferencesBaselineForWiring(t *testing.T, ctx context.Context, h *Harness, ownerCtx context.Context, sessID string, replayCompaction compaction.CompactionConfig) {
	t.Helper()
	canonical, err := h.Store.Transcript.GetMessages(ownerCtx, sessID)
	testutil.FailErr(t, "read canonical rows for baseline", err)
	h.Sessions.Manager.Runner.History.SetCompactor(compaction.NewSimpleCompactor(replayCompaction, nil))

	maxSteps := 1 + len(canonical)/max(1, replayCompaction.KeepRecentMessages)
	var prevThrough int64
	for step := 0; step < maxSteps; step++ {
		report := forceCompactSettled(t, ctx, h, sessID)
		if !report.SessionCompacted {
			break
		}
		view, ok, gerr := h.Store.Compaction.GetCompactionView(ownerCtx, sessID)
		testutil.FailErr(t, "read baseline view", gerr)
		if !ok || view.Continuation == nil {
			t.Fatalf("baseline step %d produced no continuation", step+1)
		}
		if view.Continuation.ThroughOrd <= prevThrough {
			t.Fatalf("baseline step %d did not advance ThroughOrd: %d -> %d", step+1, prevThrough, view.Continuation.ThroughOrd)
		}
		prevThrough = view.Continuation.ThroughOrd
	}
	view, ok, err := h.Store.Compaction.GetCompactionView(ownerCtx, sessID)
	testutil.FailErr(t, "verify baseline precondition", err)
	if !ok || view.Continuation == nil ||
		view.Continuation.Reason != messageview.ContinuationReasonReferencesOnly ||
		view.Continuation.SummaryThroughOrd != 0 ||
		len(pendingContinuationSources(view.Continuation)) <= replayCompaction.ChunkMaxPerPass ||
		view.Continuation.UnsummarizedGapOrd == 0 {
		t.Fatalf("multi-pass references_only baseline precondition not met: ok=%v view=%+v", ok, view)
	}
}

func stageEnrichmentBehindHeldPrefix(t *testing.T, ctx context.Context, h *Harness, ownerCtx context.Context, sessID string, replayCompaction compaction.CompactionConfig, synth *stagedReplaySummarizer) (*messageview.Continuation, int, int32) {
	t.Helper()
	buildReferencesBaselineForWiring(t, ctx, h, ownerCtx, sessID, replayCompaction)
	histSvc := h.Sessions.Manager.Runner.History
	histSvc.SetCompactor(compaction.NewSimpleCompactor(replayCompaction, synth))

	reloadedSess, err := h.Store.Sessions.Get(ownerCtx, sessID)
	testutil.FailErr(t, "reload session", err)
	// Activate the held prefix so Pass 1 spends the single discretionary
	// adoption and Pass 2 stages durably into pending.
	_, err = histSvc.Load(ownerCtx, reloadedSess)
	testutil.FailErr(t, "hold active prefix before enrichment", err)
	histSvc.Wait()
	testutil.FailErr(t, "wait after held load", histSvc.Runner.WaitContext(ownerCtx))

	var obsGen int
	var obsReason string
	var obsSummary, obsThrough int64
	var obsHasPending bool
	maxPasses := 1
	for pass := 0; pass <= maxPasses; pass++ {
		view, ok, gerr := h.Store.Compaction.GetCompactionView(ownerCtx, sessID)
		testutil.FailErr(t, "get view before reopen", gerr)
		if !ok || view.Continuation == nil {
			t.Fatal("missing view before reopen")
		}
		if pass == 0 {
			maxPasses = 1 + len(pendingContinuationSources(view.Continuation))
		}
		pending, hasPending, perr := h.Store.Compaction.GetPendingCompactionEnrichment(ownerCtx, sessID)
		testutil.FailErr(t, "get pending before reopen", perr)
		obsGen, obsReason, obsSummary, obsThrough, obsHasPending = view.Generation, view.Continuation.Reason, view.Continuation.SummaryThroughOrd, view.Continuation.ThroughOrd, hasPending
		if hasPending && pending != nil && !pending.Corrupt && pending.Continuation != nil &&
			pending.SourceGeneration == view.Generation &&
			pending.CoveredThroughOrd == view.CoveredThroughOrd &&
			pending.Continuation.SummaryThroughOrd > view.Continuation.SummaryThroughOrd {
			if pending.Continuation.Reason != messageview.ContinuationReasonReferencesOnly ||
				pending.Continuation.SummaryThroughOrd >= pending.Continuation.ThroughOrd {
				t.Fatalf("staged work already settled before reopen: %+v", pending.Continuation)
			}
			return pending.Continuation, view.Generation, synth.synthCalls.Load()
		}
		if view.Continuation.Reason == messageview.ContinuationReasonSummarized || pass == maxPasses {
			break
		}
		reloadedSess, err = h.Store.Sessions.Get(ownerCtx, sessID)
		testutil.FailErr(t, "reload session before schedule", err)
		histSvc.Schedule(ownerCtx, reloadedSess)
		histSvc.Wait()
		testutil.FailErr(t, fmt.Sprintf("wait pre-reopen pass %d", pass), histSvc.Runner.WaitContext(ownerCtx))
	}
	t.Fatalf("expected durable pending enrichment to be staged before reopen (gen=%d reason=%q summary=%d through=%d hasPending=%v)",
		obsGen, obsReason, obsSummary, obsThrough, obsHasPending)
	return nil, 0, 0
}

func verifyReopenedStagedRecovery(t *testing.T, ctx context.Context, storeDir, workspace, sessID string, client *replayLLMClient, replayCompaction compaction.CompactionConfig, stagedBeforeClose *messageview.Continuation, genBeforeClose int, callsBeforeClose int32) (int32, int, *messageview.Continuation) {
	t.Helper()
	reopen := BuildForTestAt(t, storeDir, WithLLMClient(client))
	reopen.Start(t)
	reopenSynth := &stagedReplaySummarizer{}
	reopenHist := reopen.Sessions.Manager.Runner.History
	reopenHist.SetCompactor(compaction.NewSimpleCompactor(replayCompaction, reopenSynth))
	reopenCtx := reopen.OwnerCtx(t, ctx)

	reopenSess, err := reopen.Store.Sessions.Get(reopenCtx, sessID)
	testutil.FailErr(t, "get session after reopen", err)
	if reopenSess.CompactionGeneration != genBeforeClose {
		t.Fatalf("reopened generation = %d, want %d before adoption", reopenSess.CompactionGeneration, genBeforeClose)
	}

	maxPasses := 1 + len(pendingContinuationSources(stagedBeforeClose))
	for pass := 0; pass < maxPasses; pass++ {
		view, ok, gerr := reopen.Store.Compaction.GetCompactionView(reopenCtx, sessID)
		testutil.FailErr(t, "get view during reopen recovery", gerr)
		if !ok || view.Continuation == nil {
			t.Fatal("missing view during reopen recovery")
		}
		pending, hasPending, perr := reopen.Store.Compaction.GetPendingCompactionEnrichment(reopenCtx, sessID)
		testutil.FailErr(t, "get pending during reopen recovery", perr)
		effective := view.Continuation
		if hasPending && pending != nil && !pending.Corrupt && pending.Continuation != nil && pending.SourceGeneration == view.Generation {
			effective = pending.Continuation
		}
		if effective.SummaryThroughOrd < stagedBeforeClose.SummaryThroughOrd {
			t.Fatalf("reopen regressed below proven staged coverage %d: got %d",
				stagedBeforeClose.SummaryThroughOrd, effective.SummaryThroughOrd)
		}
		if effective.Reason == messageview.ContinuationReasonSummarized {
			break
		}
		reopenHist.Schedule(reopenCtx, reopenSess)
		reopenHist.Wait()
		testutil.FailErr(t, fmt.Sprintf("wait reopen pass %d", pass), reopenHist.Runner.WaitContext(reopenCtx))
	}

	_, err = reopenHist.Load(reopenCtx, reopenSess)
	testutil.FailErr(t, "cold open load after reopen settlement", err)
	callsAfterSettle := reopenSynth.synthCalls.Load()
	if callsAfterSettle == 0 {
		t.Fatal("reopen skipped remaining synthesis for ongoing staged work")
	}
	if callsAfterSettle >= callsBeforeClose {
		t.Fatalf("reopen repeated already-staged synthesis: reopen calls=%d, pre-close calls=%d",
			callsAfterSettle, callsBeforeClose)
	}
	reopenHist.Schedule(reopenCtx, reopenSess)
	reopenHist.Wait()
	testutil.FailErr(t, "wait quiet pass after reopen", reopenHist.Runner.WaitContext(reopenCtx))
	if got := reopenSynth.synthCalls.Load(); got != callsAfterSettle {
		t.Fatalf("quiet same-generation replay after reopen spent %d extra calls, want 0", got-callsAfterSettle)
	}

	settledView, ok, err := reopen.Store.Compaction.GetCompactionView(reopenCtx, sessID)
	testutil.FailErr(t, "read settled view after reopen", err)
	if !ok || settledView.Continuation == nil ||
		settledView.Continuation.Reason != messageview.ContinuationReasonSummarized ||
		settledView.Continuation.SummaryThroughOrd != settledView.Continuation.ThroughOrd ||
		settledView.Continuation.UnsummarizedGapOrd != 0 ||
		len(settledView.Continuation.Sources) > replayCompaction.MaxContinuationSources ||
		settledView.Continuation.NextSummaryPageID != stagedBeforeClose.NextSummaryPageID+uint64(callsAfterSettle) {
		t.Fatalf("reopened view did not settle cleanly: ok=%v view=%+v (want NextSummaryPageID=%d)",
			ok, settledView, stagedBeforeClose.NextSummaryPageID+uint64(callsAfterSettle))
	}
	verifyRecalledRetainedSource(t, reopen, reopenCtx, reopenSess, workspace, settledView.Continuation)

	competing := *settledView
	competing.Generation = settledView.Generation + 1
	testutil.FailErr(t, "publish competing generation", reopen.Store.Compaction.PutCompactionView(reopenCtx, sessID, competing))
	testutil.FailErr(t, "close reopen host", reopen.Close())
	return callsAfterSettle, competing.Generation, settledView.Continuation
}

func recallCompactedRecord(t *testing.T, h *Harness, ownerCtx context.Context, sess *wire.Session, workspace string, throughOrd int64, messageID, wantHandle string) recall.HistoryEntry {
	t.Helper()
	var full strings.Builder
	var first recall.HistoryEntry
	offset := 0
	for firstPage := true; ; firstPage = false {
		args := map[string]any{
			"through_ord": throughOrd,
			"message_id":  messageID,
			"format":      "record",
		}
		if offset > 0 {
			args["offset"] = offset
		}
		rawRecall, err := h.ToolRegistry.Run(
			ownerCtx,
			recall.ToolName,
			map[string]any{"history": args},
			h.CoordinatorToolContext(t, ownerCtx, sess, workspace),
		)
		testutil.FailErr(t, "recall compacted source", err)
		var recalled recall.Result
		testutil.FailErr(t, "decode recall result", json.Unmarshal([]byte(rawRecall), &recalled))
		if recalled.Resolution != recall.ResolutionMatched || recalled.History == nil || len(recalled.History.Entries) != 1 {
			t.Fatalf("recall did not match compacted source %s: %+v", messageID, recalled)
		}
		entry := recalled.History.Entries[0]
		if entry.MessageID != messageID || !slices.Contains(entry.Handles, wantHandle) {
			t.Fatalf("recall entry mismatch for %s (%s): got id=%q handles=%v", messageID, wantHandle, entry.MessageID, entry.Handles)
		}
		if firstPage {
			first = entry
		}
		full.WriteString(entry.Content)
		if recalled.History.NextOffset == nil {
			if gotRunes := utf8.RuneCountInString(full.String()); gotRunes != first.Runes {
				t.Fatalf("recalled record %s rune count = %d, want %d", messageID, gotRunes, first.Runes)
			}
			first.Content = full.String()
			return first
		}
		nextOffset := *recalled.History.NextOffset
		if nextOffset <= offset || nextOffset > first.Runes {
			t.Fatalf("recall NextOffset made invalid progress for %s: offset=%d next=%d runes=%d",
				messageID, offset, nextOffset, first.Runes)
		}
		offset = nextOffset
	}
}

func verifyRecalledRetainedSource(t *testing.T, h *Harness, ownerCtx context.Context, sess *wire.Session, workspace string, cont *messageview.Continuation) {
	t.Helper()
	var retained *messageview.ContinuationSource
	for i := range cont.Sources {
		src := &cont.Sources[i]
		if len(src.Handles) > 0 && strings.HasPrefix(src.MessageID, "stage-tool-") {
			retained = src
			break
		}
	}
	if retained == nil {
		t.Fatal("settled continuation missing retained tool source with evidence handles")
	}
	recallCompactedRecord(t, h, ownerCtx, sess, workspace, cont.ThroughOrd, retained.MessageID, retained.Handles[0])
}

// Select the recall target from canonical storage so survival in Sources is verified independently.
func verifyDerivedRecentSeededSourceRecall(t *testing.T, h *Harness, ownerCtx context.Context, sess *wire.Session, workspace string, cont *messageview.Continuation) {
	t.Helper()
	canonical, err := h.Store.Transcript.GetMessages(ownerCtx, sess.ID)
	testutil.FailErr(t, "read canonical transcript for recall target", err)
	var target *wire.Message
	for i := len(canonical) - 1; i >= 0; i-- {
		m := &canonical[i]
		if m.Ord > 0 && m.Ord <= cont.SummaryThroughOrd &&
			strings.HasPrefix(m.ID, "seed-tool-") && len(m.EvidenceHandles) > 0 && m.ToolResult != nil {
			target = m
			break
		}
	}
	if target == nil {
		t.Fatalf("no seeded tool record found at or below SummaryThroughOrd=%d", cont.SummaryThroughOrd)
	}
	wantHandle := target.EvidenceHandles[0]
	found := false
	for _, src := range cont.Sources {
		if src.MessageID == target.ID && slices.Contains(src.Handles, wantHandle) {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("durable continuation missing derived recent summarized source %s (%s) at ord %d (SummaryThroughOrd=%d)",
			target.ID, wantHandle, target.Ord, cont.SummaryThroughOrd)
	}
	entry := recallCompactedRecord(t, h, ownerCtx, sess, workspace, cont.ThroughOrd, target.ID, wantHandle)
	if !strings.Contains(entry.Content, target.ToolResult.Content) {
		t.Fatalf("recall did not recover fixture body for %s (entry runes=%d, body len=%d)",
			target.ID, entry.Runes, len(target.ToolResult.Content))
	}
}

func testRequestEfficiencyStagedRecovery(t *testing.T) {
	ctx := t.Context()

	workspace, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "eval symlinks workspace", err)
	storeDir := t.TempDir()

	// Keep bundled call and source limits unchanged.
	replayCompaction := compaction.DefaultCompactionConfig()

	client := &replayLLMClient{}
	h := BuildForTestAt(t, storeDir, WithLLMClient(client))
	h.Start(t)

	synth := &stagedReplaySummarizer{}
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{
		ProviderID: "mock",
		Model:      "mock",
		Posture:    wire.SessionPostureBuild,
	}, workspace)
	testutil.FailErr(t, "create staged recovery session", err)
	ownerCtx := h.OwnerCtx(t, ctx)

	testutil.FailErr(t, "append staging opener", h.Store.Transcript.AppendMessages(ownerCtx, sess.ID, wire.Message{
		ID:      "stage-opener-request",
		Role:    wire.MessageRoleUser,
		Origin:  wire.MessageOriginUser,
		Content: "Inspect subsystem boundaries and retain verification evidence.",
	}))
	seedReplayLongHistory(t, h, ownerCtx, sess.ID, "stage", 100, nil)
	stagedBeforeClose, genBeforeClose, callsBeforeClose := stageEnrichmentBehindHeldPrefix(t, ctx, h, ownerCtx, sess.ID, replayCompaction, synth)
	testutil.FailErr(t, "close host with durable staged enrichment", h.Close())

	_, wantGen, _ := verifyReopenedStagedRecovery(t, ctx, storeDir, workspace, sess.ID, client, replayCompaction, stagedBeforeClose, genBeforeClose, callsBeforeClose)

	reopen2 := BuildForTestAt(t, storeDir, WithLLMClient(client))
	reopen2.Start(t)
	reopen2Ctx := reopen2.OwnerCtx(t, ctx)
	finalView, ok, err := reopen2.Store.Compaction.GetCompactionView(reopen2Ctx, sess.ID)
	testutil.FailErr(t, "read view after competing generation reopen", err)
	if !ok || finalView.Generation != wantGen || finalView.Continuation == nil ||
		finalView.Continuation.Reason != messageview.ContinuationReasonSummarized {
		t.Fatalf("competing generation did not survive reopen: ok=%v gotGen=%d wantGen=%d",
			ok, finalView.Generation, wantGen)
	}
	testutil.FailErr(t, "close reopen2 host", reopen2.Close())
}
