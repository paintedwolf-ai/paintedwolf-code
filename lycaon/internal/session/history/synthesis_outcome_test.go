package history

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type synthesisTestModel struct {
	callback func() (string, error)
	calls    int
}

func (s *synthesisTestModel) Summarize(context.Context, string, string, int) (string, error) {
	s.calls++
	return s.callback()
}

type synthesisLogRecord struct {
	Message    string `json:"msg"`
	Outcome    string `json:"outcome"`
	Reason     string `json:"reason"`
	Error      string `json:"error"`
	Generation int    `json:"generation"`
	AfterOrd   int64  `json:"summary_after_ord"`
	ThroughOrd int64  `json:"through_ord"`
	Calls      int    `json:"model_calls"`
}

func readSynthesisLog(t *testing.T, output string) []synthesisLogRecord {
	t.Helper()
	var records []synthesisLogRecord
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		var record synthesisLogRecord
		testutil.FailErr(t, "decode synthesis log", json.Unmarshal([]byte(line), &record))
		if record.Message == "continuation synthesis settled" {
			records = append(records, record)
		}
	}
	return records
}

func TestSynthesisLogsExactlyOneOutcomeWithCallCount(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	for _, tc := range []struct {
		state  string
		reason string
		calls  int
	}{
		{"published", "", 2},
		{"stale after first call", "stale", 1},
		{"model changed", "model_changed", 0},
		{"no continuation", "no_continuation", 2},
		{"no summary part", "no_summary_part", 2},
		{"no growth allowed", "would_grow", 2},
		{"unchanged source", "no_advance", 0},
		{"provider error", "error", 1},
		{"canceled", "stale", 0},
	} {
		t.Run(tc.state, func(t *testing.T) {
			testSynthesisOutcome(t, tc.state, tc.reason, tc.calls)
		})
	}
}

func testSynthesisOutcome(t *testing.T, state, reason string, calls int) {
	t.Helper()
	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	mem := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := mem.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create synthesis session", err)
	testutil.FailErr(t, "append canonical observations", mem.Transcript.AppendMessages(t.Context(), sess.ID,
		api.Message{ID: "one", Role: api.MessageRoleAssistant, Content: "First observation"},
		api.Message{ID: "two", Role: api.MessageRoleAssistant, Content: "Second observation"}))
	rows, err := mem.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read canonical observations", err)
	second := rows[1]
	record := &messageview.Continuation{Format: messageview.ContinuationFormat, Window: 8192,
		ThroughOrd: second.Ord, Reason: "references_only"}
	baseline := synthesisTestBaseline(second, record, state)
	testutil.FailErr(t, "publish test baseline", mem.Compaction.PutCompactionView(t.Context(), sess.ID, baseline))
	baseline.Continuation = record
	unit := &Service{sessionStore: mem.Sessions, transcriptStore: mem.Transcript, compactionStore: mem.Compaction, Gate: lifecycle.New(mem.Sessions), Runner: NewRunner()}
	token, err := unit.Gate.Capture(t.Context(), sess.ID)
	testutil.FailErr(t, "capture session admission", err)
	model := synthesisOutcomeModel(t, mem, sess.ID, rows[0], state)
	cfg := compaction.DefaultCompactionConfig()
	cfg.SummaryInputTokens, cfg.SummaryMessageTokens = 900, 500
	c := compaction.NewSimpleCompactor(cfg, model)
	info := compaction.SessionInfo{ID: sess.ID}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	switch state {
	case "model changed":
		testutil.FailErr(t, "replace receiver model", mem.Sessions.UpdateSession(ctx, sess.ID, func(s *api.Session) { s.ProviderID = "test-provider"; s.Model = "changed" }))
	case "canceled":
		cancel()
	case "unchanged source":
		unit.enrichment().run(ctx, token, c, info, rows, baseline)
		if model.calls == 0 {
			t.Fatal("the first pass must attempt synthesis")
		}
		output.Reset()
		model.calls = 0
	}
	unit.enrichment().run(ctx, token, c, info, rows, baseline)
	logs := readSynthesisLog(t, output.String())
	expected := "published"
	if reason != "" {
		expected = "discarded"
	}
	if len(logs) != 1 {
		t.Fatalf("expected one outcome, got %+v", logs)
	}
	log := logs[0]
	if log.Outcome == "published" {
		view, ok, err := mem.Compaction.GetCompactionView(t.Context(), sess.ID)
		testutil.FailErr(t, "load enriched continuation", err)
		if !ok || view.Continuation.RenderTokens == 0 {
			t.Fatal("the accepted projection did not keep its display budget")
		}
		rendered, err := compaction.RenderContinuation(t.Context(), view.Continuation, info.RecallAvailable, 0)
		testutil.FailErr(t, "rerender accepted continuation", err)
		if rendered != view.Messages[0].Content {
			t.Fatal("rerendering changed the accepted projection")
		}
	}
	if log.Outcome != expected || log.Reason != reason || log.Calls != calls || model.calls != calls ||
		log.Generation != 1 || log.AfterOrd != 0 || log.ThroughOrd != second.Ord ||
		(log.Error != "") != (reason == "error") {
		t.Fatalf("synthesis outcome = %+v, provider calls = %d", log, model.calls)
	}
}

func synthesisTestBaseline(last api.Message, record *messageview.Continuation, state string) store.CompactionView {
	text := strings.Repeat("Prior continuation content. ", 125)
	if state == "no growth allowed" || state == "unchanged source" {
		text = "short"
	}
	view := store.CompactionView{Generation: 1, CoveredThroughOrd: last.Ord, CoveredThroughID: last.ID, SourceSeq: last.Seq,
		Continuation: record, Messages: []api.Message{{ID: "record", Role: api.MessageRoleAssistant, Content: text,
			ContentParts: []api.MessageContentPart{{Content: text, Source: "compaction_summary"}}}}}
	switch state {
	case "no continuation":
		view.Continuation = nil
	case "no summary part":
		view.Messages[0].ContentParts = nil
	}
	return view
}

func synthesisOutcomeModel(t *testing.T, mem *store.Repositories, sessionID string, first api.Message, state string) *synthesisTestModel {
	t.Helper()
	return &synthesisTestModel{callback: func() (string, error) {
		switch state {
		case "stale after first call":
			first.Content = "Corrected first observation"
			_, err := mem.Transcript.UpdateMessage(t.Context(), sessionID, first.ID, first)
			testutil.FailErr(t, "make source stale between pages", err)
		case "provider error":
			return "", errors.New("fixture provider error")
		}
		return `{"facts":["Accepted observation"],"completed":[],"pending":[],"reacquire":[],"constraints":[]}`, nil
	}}
}

func TestIdleReferencesOnlyContinuationGetsOneBoundedEnrichment(t *testing.T) {
	cfg := compaction.DefaultCompactionConfig()
	svc, mem := newCompactionManager(t, cfg)
	svc.recallAvailable = func(context.Context, *api.Session) bool { return true }
	failCalls := true
	model := &synthesisTestModel{callback: func() (string, error) {
		if failCalls {
			return "", errors.New("fixture provider unavailable")
		}
		return `{"facts":["Enriched observation"],"completed":[],"pending":[],"reacquire":[],"constraints":[]}`, nil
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
	svc.runBackgroundCompactionPage(t.Context(), sessNoAdvance.ID, sc)
	testutil.FailErr(t, "wait first idle attempt", svc.Runner.WaitContext(t.Context()))
	if model.calls != 1 {
		t.Fatalf("first idle pass made %d calls, want 1 bounded attempt", model.calls)
	}
	model.calls = 0
	svc.runBackgroundCompactionPage(t.Context(), sessNoAdvance.ID, sc)
	testutil.FailErr(t, "wait repeated idle attempt", svc.Runner.WaitContext(t.Context()))
	if model.calls != 0 {
		t.Fatalf("repeated idle pass without progress made %d calls, want 0", model.calls)
	}

	// When the provider succeeds, an idle references_only view advances coverage
	// to summarized and subsequent idle passes make no further calls.
	failCalls = false
	model.calls = 0
	sessAdvance, rows := seedIdleView("advance")
	svc.runBackgroundCompactionPage(t.Context(), sessAdvance.ID, sc)
	testutil.FailErr(t, "wait idle enrichment publication", svc.Runner.WaitContext(t.Context()))
	view, ok, err := mem.Compaction.GetCompactionView(t.Context(), sessAdvance.ID)
	testutil.FailErr(t, "read enriched view", err)
	if !ok || view.Continuation == nil || view.Continuation.SummaryThroughOrd != rows[1].Ord ||
		view.Continuation.Reason != messageview.ContinuationReasonSummarized || model.calls != 1 {
		t.Fatalf("idle enrichment = %+v calls=%d", view, model.calls)
	}
	model.calls = 0
	svc.runBackgroundCompactionPage(t.Context(), sessAdvance.ID, sc)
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
		return `{"facts":["Recovered all omitted sources"],"completed":[],"pending":[],"reacquire":[],"constraints":[]}`, nil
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
	svc.runBackgroundCompactionPage(t.Context(), sess.ID, sc)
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
	cfg.MessageSlice = 80
	cfg.MaxContinuationSources = 4
	svc, mem := newCompactionManager(t, cfg)
	svc.recallAvailable = func(context.Context, *api.Session) bool { return true }
	model := &synthesisTestModel{callback: func() (string, error) {
		return `{"facts":["Recovered gap beyond excluded pages"],"completed":[],"pending":[],"reacquire":[],"constraints":[]}`, nil
	}}
	sc := compaction.NewSimpleCompactor(cfg, model)
	svc.SetCompactor(sc)

	sess, err := mem.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	// Seed 319 genuinely excluded workflow-boundary rows followed by an empty
	// assistant tool-call message right at the 4-page boundary (ord 320), its
	// tool result on the next page (ord 321), and 4 retained recorded-detail rows.
	var msgs []api.Message
	for i := 1; i <= 319; i++ {
		msgs = append(msgs, api.Message{
			ID:      fmt.Sprintf("excl-%03d", i),
			Role:    api.MessageRoleUser,
			Kind:    api.MessageKindWorkflowBoundary,
			Content: fmt.Sprintf("workflow boundary %03d.", i),
		})
	}
	msgs = append(msgs,
		api.Message{
			ID:        "omitted-call-320",
			Role:      api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{{ID: "call-320", Name: "read", Args: map[string]any{"path": "gap.go"}}},
		},
		api.Message{
			ID:         "omitted-res-321",
			Role:       api.MessageRoleTool,
			Content:    "omitted tool result beyond excluded pages.",
			ToolResult: &api.ToolResult{ToolCallID: "call-320", Tool: "read", Content: "omitted tool result beyond excluded pages."},
		},
	)
	for i := 322; i <= 325; i++ {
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
		Sources: []messageview.ContinuationSource{
			{MessageID: rows[321].ID, Ord: rows[321].Ord, Conclusion: "recorded", Disposition: messageview.ContinuationSourceSummary},
			{MessageID: rows[322].ID, Ord: rows[322].Ord, Conclusion: "recorded", Disposition: messageview.ContinuationSourceSummary},
			{MessageID: rows[323].ID, Ord: rows[323].Ord, Conclusion: "recorded", Disposition: messageview.ContinuationSourceSummary},
			{MessageID: rows[324].ID, Ord: rows[324].Ord, Conclusion: "recorded", Disposition: messageview.ContinuationSourceSummary},
		},
	}
	baseline := synthesisTestBaseline(last, record, "published")
	testutil.FailErr(t, "persist baseline with excluded prefix", mem.Compaction.PutCompactionView(t.Context(), sess.ID, baseline))

	// Pass 1: bounded scan crosses 319 genuinely excluded workflow-boundary rows,
	// trims before the open tool-call row at ord 320 (never dropping it), and
	// publishes SummaryThroughOrd=rows[318].Ord, UnsummarizedGapOrd=rows[319].Ord.
	svc.runBackgroundCompactionPage(t.Context(), sess.ID, sc)
	testutil.FailErr(t, "wait pass 1 excluded scan", svc.Runner.WaitContext(t.Context()))
	view1, ok, err := mem.Compaction.GetCompactionView(t.Context(), sess.ID)
	testutil.FailErr(t, "reload after pass 1", err)
	if !ok || view1.Continuation == nil || view1.Continuation.SummaryThroughOrd != rows[318].Ord ||
		view1.Continuation.UnsummarizedGapOrd != rows[319].Ord ||
		view1.Continuation.Reason != messageview.ContinuationReasonReferencesOnly || model.calls != 0 {
		t.Fatalf("pass 1 did not publish bounded cursor advance before tool boundary: view=%+v calls=%d", view1.Continuation, model.calls)
	}

	// Pass 2: reloads from SQLite, starts at rows[318].Ord, preserves the complete
	// tool group (rows[319], rows[320]), synthesizes it without re-synthesizing
	// retained rows 322..325, clears UnsummarizedGapOrd, and publishes summarized coverage.
	svc.runBackgroundCompactionPage(t.Context(), sess.ID, sc)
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
	svc.runBackgroundCompactionPage(t.Context(), sess.ID, sc)
	testutil.FailErr(t, "wait pass 3 settled", svc.Runner.WaitContext(t.Context()))
	if model.calls != 0 {
		t.Fatalf("settled view made %d extra calls, want 0", model.calls)
	}
}
