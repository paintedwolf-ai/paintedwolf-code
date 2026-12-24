package history

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestIdleReferencesOnlyContinuationGetsOneBoundedEnrichment(t *testing.T) {
	cfg := compaction.DefaultCompactionConfig()
	svc, mem := newCompactionManager(t, cfg)
	svc.recallAvailable = func(context.Context, *api.Session) bool { return true }
	failCalls := true
	model := &synthesisTestModel{callback: func() (string, error) {
		if failCalls {
			return "", errors.New("fixture provider unavailable")
		}
		return `{"facts":["Enriched observation"],"completed":[],"reacquire":[]}`, nil
	}}
	sc := compaction.NewSimpleCompactor(cfg, model)
	svc.SetCompactor(sc)

	seedIdleView := func(prefix string) (*api.Session, []api.Message) {
		sess, err := mem.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create idle enrichment session", err)
		testutil.FailErr(t, "append canonical rows", mem.Transcript.AppendMessages(t.Context(), sess.ID,
			api.Message{ID: prefix + "-one", Role: api.MessageRoleAssistant, Content: "first recorded observation."},
			api.Message{ID: prefix + "-two", Role: api.MessageRoleAssistant, Content: "second recorded observation."}))
		rows, err := mem.Transcript.GetMessages(t.Context(), sess.ID)
		testutil.FailErr(t, "read canonical rows", err)
		last := rows[len(rows)-1]
		record := &messageview.Continuation{
			Format:     messageview.ContinuationFormat,
			Window:     8192,
			ThroughOrd: last.Ord,
			Reason:     messageview.ContinuationReasonReferencesOnly,
			Sources: []messageview.ContinuationSource{
				{MessageID: rows[0].ID, Ord: rows[0].Ord, Disposition: messageview.ContinuationSourceReference},
				{MessageID: rows[1].ID, Ord: rows[1].Ord, Disposition: messageview.ContinuationSourceReference},
			},
		}
		baseline := synthesisTestBaseline(last, record, "published")
		testutil.FailErr(t, "publish references_only baseline", mem.Compaction.PutCompactionView(t.Context(), sess.ID, baseline))
		return sess, rows
	}

	// An idle references_only view whose enrichment makes no progress gets one
	// bounded attempt; the coverage-range no-advance memo stops repeats.
	sessNoAdvance, _ := seedIdleView("no-advance")
	svc.runBackgroundCompaction(t.Context(), sessNoAdvance.ID)
	testutil.FailErr(t, "wait first idle attempt", svc.Runner.WaitContext(t.Context()))
	if model.calls != 1 {
		t.Fatalf("first idle pass made %d calls, want 1 bounded attempt", model.calls)
	}
	model.calls = 0
	svc.runBackgroundCompaction(t.Context(), sessNoAdvance.ID)
	testutil.FailErr(t, "wait repeated idle attempt", svc.Runner.WaitContext(t.Context()))
	if model.calls != 0 {
		t.Fatalf("repeated idle pass without progress made %d calls, want 0", model.calls)
	}

	// When the provider succeeds, an idle references_only view advances coverage
	// to summarized and subsequent idle passes make no further calls.
	failCalls = false
	model.calls = 0
	sessAdvance, rows := seedIdleView("advance")
	svc.runBackgroundCompaction(t.Context(), sessAdvance.ID)
	testutil.FailErr(t, "wait idle enrichment publication", svc.Runner.WaitContext(t.Context()))
	view, ok, err := mem.Compaction.GetCompactionView(t.Context(), sessAdvance.ID)
	testutil.FailErr(t, "read enriched view", err)
	if !ok || view.Continuation == nil || view.Continuation.SummaryThroughOrd != rows[1].Ord ||
		view.Continuation.Reason != messageview.ContinuationReasonSummarized || model.calls != 1 {
		t.Fatalf("idle enrichment = %+v calls=%d", view, model.calls)
	}
	model.calls = 0
	svc.runBackgroundCompaction(t.Context(), sessAdvance.ID)
	testutil.FailErr(t, "wait settled idle pass", svc.Runner.WaitContext(t.Context()))
	if model.calls != 0 {
		t.Fatalf("settled summarized view made %d extra calls, want 0", model.calls)
	}
}

func TestIdleEnrichmentRecoversOmittedSourcesAboveCapAfterPersistedReload(t *testing.T) {
	cfg := compaction.DefaultCompactionConfig()
	cfg.MaxContinuationSources = 4
	svc, mem := newCompactionManager(t, cfg)
	svc.recallAvailable = func(context.Context, *api.Session) bool { return true }
	model := &synthesisTestModel{callback: func() (string, error) {
		return `{"facts":["Recovered all omitted sources"],"completed":[],"reacquire":[]}`, nil
	}}
	sc := compaction.NewSimpleCompactor(cfg, model)
	svc.SetCompactor(sc)

	sess, err := mem.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	var msgs []api.Message
	for i := 1; i <= 6; i++ {
		msgs = append(msgs, api.Message{
			ID:      fmt.Sprintf("overcap-%02d", i),
			Role:    api.MessageRoleAssistant,
			Content: fmt.Sprintf("canonical observation %02d.", i),
		})
	}
	testutil.FailErr(t, "append canonical rows", mem.Transcript.AppendMessages(t.Context(), sess.ID, msgs...))
	rows, err := mem.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read canonical rows", err)
	last := rows[len(rows)-1]

	// Persist a references_only continuation whose bounded Sources (cap=4)
	// retained rows 3..6 and omitted older unsummarized rows 1..2.
	record := &messageview.Continuation{
		Format:             messageview.ContinuationFormat,
		Window:             8192,
		ThroughOrd:         last.Ord,
		UnsummarizedGapOrd: rows[0].Ord,
		Reason:             messageview.ContinuationReasonReferencesOnly,
		Sources: []messageview.ContinuationSource{
			{MessageID: rows[2].ID, Ord: rows[2].Ord, Conclusion: "recorded", Disposition: messageview.ContinuationSourceReference},
			{MessageID: rows[3].ID, Ord: rows[3].Ord, Conclusion: "recorded", Disposition: messageview.ContinuationSourceReference},
			{MessageID: rows[4].ID, Ord: rows[4].Ord, Conclusion: "recorded", Disposition: messageview.ContinuationSourceReference},
			{MessageID: rows[5].ID, Ord: rows[5].Ord, Conclusion: "recorded", Disposition: messageview.ContinuationSourceReference},
		},
	}
	baseline := synthesisTestBaseline(last, record, "published")
	testutil.FailErr(t, "persist capped baseline", mem.Compaction.PutCompactionView(t.Context(), sess.ID, baseline))

	// Idle pass reloads from SQLite, recovers omitted rows 1..2 via ReadSourcesAfter,
	// summarizes all 6 rows, clears UnsummarizedGapOrd, and advances SummaryThroughOrd.
	svc.runBackgroundCompaction(t.Context(), sess.ID)
	testutil.FailErr(t, "wait idle gap recovery", svc.Runner.WaitContext(t.Context()))
	view, ok, err := mem.Compaction.GetCompactionView(t.Context(), sess.ID)
	testutil.FailErr(t, "reload enriched view", err)
	if !ok || view.Continuation == nil || view.Continuation.SummaryThroughOrd != last.Ord ||
		view.Continuation.UnsummarizedGapOrd != 0 || view.Continuation.Reason != messageview.ContinuationReasonSummarized ||
		len(view.Continuation.Sources) > cfg.MaxContinuationSources || model.calls == 0 {
		t.Fatalf("persisted reload gap recovery failed: view=%+v calls=%d", view.Continuation, model.calls)
	}
}

func TestIdleEnrichmentAdvancesAcrossFullExcludedPagesToReachGap(t *testing.T) {
	cfg := compaction.DefaultCompactionConfig()
	cfg.MessageSlice = 8
	cfg.ChunkMaxPerPass = 3
	cfg.MaxContinuationSources = 4
	svc, mem := newCompactionManager(t, cfg)
	svc.recallAvailable = func(context.Context, *api.Session) bool { return true }
	model := &synthesisTestModel{callback: func() (string, error) {
		return `{"facts":["Recovered gap beyond excluded pages"],"completed":[],"reacquire":[]}`, nil
	}}
	sc := compaction.NewSimpleCompactor(cfg, model)
	svc.SetCompactor(sc)

	sess, err := mem.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	// Place a call at the scan limit and its result on the next page.
	callIndex := cfg.ChunkMaxPerPass*cfg.MessageSlice - 1
	var msgs []api.Message
	for i := 1; i <= callIndex; i++ {
		msgs = append(msgs, api.Message{
			ID:      fmt.Sprintf("excl-%03d", i),
			Role:    api.MessageRoleUser,
			Kind:    api.MessageKindWorkflowBoundary,
			Content: fmt.Sprintf("workflow boundary %03d.", i),
		})
	}
	msgs = append(msgs,
		api.Message{
			ID:        "omitted-call",
			Role:      api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{{ID: "open-call", Name: "read", Args: map[string]any{"path": "gap.go"}}},
		},
		api.Message{
			ID:         "omitted-result",
			Role:       api.MessageRoleTool,
			Content:    "omitted tool result beyond excluded pages.",
			ToolResult: &api.ToolResult{ToolCallID: "open-call", Tool: "read", Content: "omitted tool result beyond excluded pages."},
		},
	)
	for i := range cfg.MaxContinuationSources {
		msgs = append(msgs, api.Message{
			ID:      fmt.Sprintf("retained-%03d", i),
			Role:    api.MessageRoleAssistant,
			Content: fmt.Sprintf("retained recorded observation %03d.", i),
		})
	}
	testutil.FailErr(t, "append canonical rows", mem.Transcript.AppendMessages(t.Context(), sess.ID, msgs...))
	rows, err := mem.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read canonical rows", err)
	last := rows[len(rows)-1]

	record := &messageview.Continuation{
		Format:             messageview.ContinuationFormat,
		Window:             8192,
		ThroughOrd:         last.Ord,
		UnsummarizedGapOrd: rows[0].Ord,
		Reason:             messageview.ContinuationReasonReferencesOnly,
	}
	for _, row := range rows[callIndex+2:] {
		record.Sources = append(record.Sources, messageview.ContinuationSource{MessageID: row.ID, Ord: row.Ord, Conclusion: "recorded", Disposition: messageview.ContinuationSourceSummary})
	}
	baseline := synthesisTestBaseline(last, record, "published")
	testutil.FailErr(t, "persist baseline with excluded prefix", mem.Compaction.PutCompactionView(t.Context(), sess.ID, baseline))

	// Stop before the open call.
	svc.runBackgroundCompaction(t.Context(), sess.ID)
	testutil.FailErr(t, "wait pass 1 excluded scan", svc.Runner.WaitContext(t.Context()))
	view1, ok, err := mem.Compaction.GetCompactionView(t.Context(), sess.ID)
	testutil.FailErr(t, "reload after pass 1", err)
	if !ok || view1.Continuation == nil || view1.Continuation.SummaryThroughOrd != rows[callIndex-1].Ord ||
		view1.Continuation.UnsummarizedGapOrd != rows[callIndex].Ord ||
		view1.Continuation.Reason != messageview.ContinuationReasonReferencesOnly || model.calls != 0 {
		t.Fatalf("pass 1 did not publish bounded cursor advance before tool boundary: view=%+v calls=%d", view1.Continuation, model.calls)
	}

	// Reload and synthesize the complete group.
	svc.runBackgroundCompaction(t.Context(), sess.ID)
	testutil.FailErr(t, "wait pass 2 gap synthesis", svc.Runner.WaitContext(t.Context()))
	view2, ok, err := mem.Compaction.GetCompactionView(t.Context(), sess.ID)
	testutil.FailErr(t, "reload after pass 2", err)
	if !ok || view2.Continuation == nil || view2.Continuation.SummaryThroughOrd != last.Ord ||
		view2.Continuation.UnsummarizedGapOrd != 0 || view2.Continuation.Reason != messageview.ContinuationReasonSummarized ||
		model.calls != 1 {
		t.Fatalf("pass 2 did not converge across tool boundary: view=%+v calls=%d", view2.Continuation, model.calls)
	}

	// Pass 3: settled view makes zero further calls.
	model.calls = 0
	svc.runBackgroundCompaction(t.Context(), sess.ID)
	testutil.FailErr(t, "wait pass 3 settled", svc.Runner.WaitContext(t.Context()))
	if model.calls != 0 {
		t.Fatalf("settled view made %d extra calls, want 0", model.calls)
	}
}
