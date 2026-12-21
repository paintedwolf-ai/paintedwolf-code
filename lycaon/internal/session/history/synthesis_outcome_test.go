package history

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
	"github.com/lycaon/lycaon/internal/testdbfixture"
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
		api.Message{ID: "one", Role: api.MessageRoleAssistant, Content: strings.Repeat("First observation. ", 90)},
		api.Message{ID: "two", Role: api.MessageRoleAssistant, Content: strings.Repeat("Second observation. ", 90)}))
	rows, err := mem.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read canonical observations", err)
	second := rows[1]
	record := &messageview.Continuation{Format: messageview.ContinuationFormat, Window: 8192,
		ThroughOrd: second.Ord, Reason: "references_only", Sources: []messageview.ContinuationSource{
			{MessageID: rows[0].ID, Ord: rows[0].Ord, Disposition: messageview.ContinuationSourceReference},
			{MessageID: second.ID, Ord: second.Ord, Disposition: messageview.ContinuationSourceReference},
		}}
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
		unit.continuationEnricher().run(ctx, token, c, info, rows, baseline)
		if model.calls == 0 {
			t.Fatal("the first pass must attempt synthesis")
		}
		output.Reset()
		model.calls = 0
	}
	unit.continuationEnricher().run(ctx, token, c, info, rows, baseline)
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
		return `{"facts":["Accepted observation"],"completed":[],"reacquire":[]}`, nil
	}}
}

func TestSynthesisAcceptsAndPersistsEarlierReferenceGapBeforeLaterSummarizedPage(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	mem := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := mem.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "append canonical observations", mem.Transcript.AppendMessages(t.Context(), sess.ID,
		api.Message{ID: "one", Role: api.MessageRoleAssistant, Content: strings.Repeat("First observation. ", 40)},
		api.Message{ID: "two", Role: api.MessageRoleAssistant, Content: strings.Repeat("Second observation. ", 40)}))
	rows, err := mem.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read canonical observations", err)

	// Simulate an unprocessed/failed earlier page (one) before a later summarized page (two),
	// where SummaryThroughOrd already equals ThroughOrd.
	record := &messageview.Continuation{
		Format:            messageview.ContinuationFormat,
		Window:            8192,
		ThroughOrd:        rows[1].Ord,
		SummaryThroughOrd: rows[1].Ord,
		Reason:            messageview.ContinuationReasonReferencesOnly,
		NextSummaryPageID: 2,
		Sources: []messageview.ContinuationSource{
			{MessageID: rows[0].ID, Ord: rows[0].Ord, Disposition: messageview.ContinuationSourceReference},
			{MessageID: rows[1].ID, Ord: rows[1].Ord, Disposition: "summarized", SummaryPages: []uint64{1}, SummaryComplete: true},
		},
		Summary: messageview.ContinuationSummary{
			Facts: []messageview.ContinuationSummaryItem{{Text: "Second observation", PageID: 1, StartOrd: rows[1].Ord, EndOrd: rows[1].Ord}},
		},
	}
	baseline := synthesisTestBaseline(rows[1], record, "published")
	testutil.FailErr(t, "publish test baseline", mem.Compaction.PutCompactionView(t.Context(), sess.ID, baseline))
	baseline.Continuation = record

	unit := &Service{sessionStore: mem.Sessions, transcriptStore: mem.Transcript, compactionStore: mem.Compaction, Gate: lifecycle.New(mem.Sessions), Runner: NewRunner()}
	token, err := unit.Gate.Capture(t.Context(), sess.ID)
	testutil.FailErr(t, "capture session admission", err)
	model := &synthesisTestModel{callback: func() (string, error) {
		return `{"facts":["First observation"],"completed":[],"reacquire":[]}`, nil
	}}
	cfg := compaction.DefaultCompactionConfig()
	cfg.SummaryInputTokens, cfg.SummaryMessageTokens = 900, 500
	c := compaction.NewSimpleCompactor(cfg, model)
	info := compaction.SessionInfo{
		ID: sess.ID,
		ReadSource: func(ctx context.Context, messageID string) (api.Message, bool, error) {
			for _, r := range rows {
				if r.ID == messageID {
					return r, true, nil
				}
			}
			return api.Message{}, false, nil
		},
	}

	unit.continuationEnricher().run(t.Context(), token, c, info, nil, baseline)
	logs := readSynthesisLog(t, output.String())
	if len(logs) != 1 || logs[0].Outcome != "published" || logs[0].Reason != "" {
		t.Fatalf("expected earlier reference gap enrichment to publish, got %+v", logs)
	}
	view, ok, err := mem.Compaction.GetCompactionView(t.Context(), sess.ID)
	testutil.FailErr(t, "load persisted continuation", err)
	if !ok || view.Continuation == nil {
		t.Fatal("missing persisted continuation")
	}
	if view.Continuation.Reason != messageview.ContinuationReasonSummarized {
		t.Fatalf("Reason = %q, want %q", view.Continuation.Reason, messageview.ContinuationReasonSummarized)
	}
	if view.Continuation.Sources[0].Disposition == messageview.ContinuationSourceReference {
		t.Fatalf("earlier gap remained reference-only: %+v", view.Continuation.Sources)
	}
}

func TestSynthesisEqualCountPendingReplacementAvoidsChurnAndLostWork(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	var output bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	mem := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := mem.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "append canonical observations", mem.Transcript.AppendMessages(t.Context(), sess.ID,
		api.Message{ID: "one", Role: api.MessageRoleAssistant, Content: strings.Repeat("First observation. ", 40)},
		api.Message{ID: "two", Role: api.MessageRoleAssistant, Content: strings.Repeat("Second observation. ", 40)},
		api.Message{ID: "three", Role: api.MessageRoleAssistant, Content: strings.Repeat("Third observation. ", 40)}))
	rows, err := mem.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read canonical observations", err)

	makeView := func(pendingIdx, summarizedIdx int) store.CompactionView {
		sources := []messageview.ContinuationSource{
			{MessageID: rows[0].ID, Ord: rows[0].Ord, Disposition: "summarized", SummaryPages: []uint64{1}, SummaryComplete: true},
			{MessageID: rows[1].ID, Ord: rows[1].Ord, Disposition: "summarized", SummaryPages: []uint64{1}, SummaryComplete: true},
			{MessageID: rows[2].ID, Ord: rows[2].Ord, Disposition: "summarized", SummaryPages: []uint64{1}, SummaryComplete: true},
		}
		sources[pendingIdx].Disposition = messageview.ContinuationSourceReference
		sources[pendingIdx].SummaryPages = nil
		sources[pendingIdx].SummaryComplete = false
		record := &messageview.Continuation{
			Format:            messageview.ContinuationFormat,
			Window:            8192,
			ThroughOrd:        rows[2].Ord,
			SummaryThroughOrd: rows[2].Ord,
			Reason:            messageview.ContinuationReasonReferencesOnly,
			NextSummaryPageID: 2,
			Sources:           sources,
			Summary: messageview.ContinuationSummary{
				Facts: []messageview.ContinuationSummaryItem{{Text: "Existing fact", PageID: 1, StartOrd: rows[summarizedIdx].Ord, EndOrd: rows[2].Ord}},
			},
		}
		v := synthesisTestBaseline(rows[2], record, "published")
		v.Continuation = record
		return v
	}

	unit := &Service{sessionStore: mem.Sessions, transcriptStore: mem.Transcript, compactionStore: mem.Compaction, Gate: lifecycle.New(mem.Sessions), Runner: NewRunner()}
	token, err := unit.Gate.Capture(t.Context(), sess.ID)
	testutil.FailErr(t, "capture session admission", err)
	cfg := compaction.DefaultCompactionConfig()
	cfg.SummaryInputTokens, cfg.SummaryMessageTokens = 900, 500
	readSource := func(_ context.Context, messageID string) (api.Message, bool, error) {
		for _, r := range rows {
			if r.ID == messageID {
				return r, true, nil
			}
		}
		return api.Message{}, false, nil
	}
	info := compaction.SessionInfo{ID: sess.ID, ReadSource: readSource}

	// Pass 1: pending={one} fails; retry on identical pending={one} must dedup (no churn).
	viewOne := makeView(0, 1)
	testutil.FailErr(t, "publish viewOne", mem.Compaction.PutCompactionView(t.Context(), sess.ID, viewOne))
	failing := &synthesisTestModel{callback: func() (string, error) { return "", errors.New("fixture failure") }}
	unit.continuationEnricher().run(t.Context(), token, compaction.NewSimpleCompactor(cfg, failing), info, nil, viewOne)
	if failing.calls != 1 {
		t.Fatalf("first pass calls = %d, want 1", failing.calls)
	}
	output.Reset()
	failing.calls = 0
	unit.continuationEnricher().run(t.Context(), token, compaction.NewSimpleCompactor(cfg, failing), info, nil, viewOne)
	if logs := readSynthesisLog(t, output.String()); len(logs) != 1 || logs[0].Reason != "no_advance" || failing.calls != 0 {
		t.Fatalf("duplicate pending={one} pass was not deduped: logs=%+v calls=%d", logs, failing.calls)
	}

	// Pass 2: equal-count replacement pending={two} (still 1 pending source, same SummaryThroughOrd)
	// must NOT be deduped against pending={one} and must publish.
	viewTwo := makeView(1, 0)
	viewTwo.Generation = viewOne.Generation + 1
	testutil.FailErr(t, "publish viewTwo", mem.Compaction.PutCompactionView(t.Context(), sess.ID, viewTwo))
	output.Reset()
	succeeding := &synthesisTestModel{callback: func() (string, error) {
		return `{"facts":["Second observation"],"completed":[],"reacquire":[]}`, nil
	}}
	unit.continuationEnricher().run(t.Context(), token, compaction.NewSimpleCompactor(cfg, succeeding), info, nil, viewTwo)
	if logs := readSynthesisLog(t, output.String()); len(logs) != 1 || logs[0].Outcome != "published" || succeeding.calls != 1 {
		t.Fatalf("equal-count replacement pending={two} did not publish: logs=%+v calls=%d", logs, succeeding.calls)
	}
	persisted, ok, err := mem.Compaction.GetCompactionView(t.Context(), sess.ID)
	testutil.FailErr(t, "reload persisted viewTwo", err)
	if !ok || persisted.Continuation == nil || persisted.Continuation.Reason != messageview.ContinuationReasonSummarized ||
		persisted.Continuation.Sources[1].IsPendingReference() {
		t.Fatalf("persisted viewTwo did not close pending={two}: %+v", persisted.Continuation)
	}
}

func TestCompactionViewRoundTripRetainsSummaryEvictedProvenance(t *testing.T) {
	database := testdbfixture.Open(t, "evicted-provenance.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	sqlStore := store.NewSQL(database)
	sess, err := sqlStore.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "append rows", sqlStore.Transcript.AppendMessages(t.Context(), sess.ID,
		api.Message{ID: "m1", Role: api.MessageRoleAssistant, Content: "first"},
		api.Message{ID: "m2", Role: api.MessageRoleAssistant, Content: "second"},
	))
	rows, err := sqlStore.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read rows", err)
	last := rows[len(rows)-1]
	view := store.CompactionView{
		Generation:        1,
		CoveredThroughOrd: last.Ord,
		CoveredThroughID:  last.ID,
		SourceSeq:         last.Seq,
		Continuation: &messageview.Continuation{
			Format:            messageview.ContinuationFormat,
			ThroughOrd:        last.Ord,
			SummaryThroughOrd: last.Ord,
			Reason:            messageview.ContinuationReasonReferencesOnly,
			Sources: []messageview.ContinuationSource{
				{MessageID: "m1", Ord: rows[0].Ord, Disposition: messageview.ContinuationSourceReference, SummaryEvicted: true},
				{MessageID: "m2", Ord: rows[1].Ord, Disposition: messageview.ContinuationSourceReference, SummaryEvicted: false},
			},
		},
		Messages: []api.Message{{
			ID:           "summary",
			Role:         api.MessageRoleAssistant,
			Content:      "summary",
			ContentParts: []api.MessageContentPart{{Content: "summary", Source: api.ContentSourceCompactionSummary}},
		}},
	}
	testutil.FailErr(t, "put view", sqlStore.Compaction.PutCompactionView(t.Context(), sess.ID, view))
	reloaded, ok, err := sqlStore.Compaction.GetCompactionView(t.Context(), sess.ID)
	testutil.FailErr(t, "get view", err)
	if !ok || reloaded.Continuation == nil || len(reloaded.Continuation.Sources) != 2 {
		t.Fatalf("unexpected reloaded view: ok=%v view=%+v", ok, reloaded)
	}
	evicted, pending := reloaded.Continuation.Sources[0], reloaded.Continuation.Sources[1]
	if !evicted.SummaryEvicted || evicted.IsPendingReference() {
		t.Fatalf("evicted source lost provenance across SQLite round trip: %+v", evicted)
	}
	if pending.SummaryEvicted || !pending.IsPendingReference() {
		t.Fatalf("pending source lost provenance across SQLite round trip: %+v", pending)
	}
}
