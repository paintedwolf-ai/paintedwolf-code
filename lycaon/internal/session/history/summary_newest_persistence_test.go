package history

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/session/limits/limitstest"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type scriptedSummaryModel struct {
	replies []string
	calls   int
}

func (m *scriptedSummaryModel) Summarize(_ context.Context, _, _ string, _ int) (string, error) {
	if m.calls >= len(m.replies) {
		return "", fmt.Errorf("unexpected summarizer call %d", m.calls+1)
	}
	reply := m.replies[m.calls]
	m.calls++
	return reply, nil
}

func testSummaryJSON(t *testing.T, facts []string) string {
	t.Helper()
	raw, err := json.Marshal(map[string][]string{
		"facts":     facts,
		"completed": {},
		"reacquire": {},
	})
	testutil.FailErr(t, "marshal scripted summary", err)
	return string(raw)
}

func TestSummaryNewestCoverageSurvivesPersistedGenerationsAndReopen(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "newest-generations.db")

	sqlDB1 := testdbfixture.OpenPath(t, dbPath)
	testdbseed.InsertProjectRoot(t, sqlDB1, testdbseed.DefaultProjectID, dir)
	st1 := store.NewSQL(sqlDB1)

	sess, err := st1.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	testutil.FailErr(t, "append gen1 messages", st1.Transcript.AppendMessages(t.Context(), sess.ID,
		api.Message{ID: "g1-m1", Role: api.MessageRoleAssistant, Content: "gen1-p1 " + strings.Repeat("a", 1392)},
		api.Message{ID: "g1-m2", Role: api.MessageRoleAssistant, Content: "gen1-p2 " + strings.Repeat("b", 1302)},
		api.Message{ID: "g1-tail", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Continue.", ContextPinned: true},
	))
	rows1, err := st1.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read gen1 transcript", err)

	cfg := compaction.DefaultCompactionConfig()
	cfg.Enabled = true
	cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 64000})
	cfg.KeepRecentMessages = 1
	cfg.SessionMinSavingsTokens = 1
	cfg.ChunkTokenThreshold = 1_000_000
	cfg.SummaryInputTokens = 600
	cfg.SummaryMessageTokens = 500
	cfg.ChunkMaxPerPass = 8

	p1Facts := []string{"g1-p1-01", "g1-p1-02", "g1-p1-03", "g1-p1-04", "g1-p1-05", "g1-p1-06", "g1-p1-07", "g1-p1-08"}
	p2Facts := []string{"g1-p2-01", "g1-p2-02", "g1-p2-03", "g1-p2-04", "g1-p2-05", "g1-p2-06", "g1-p2-07", "g1-p2-08"}
	model1 := &scriptedSummaryModel{replies: []string{testSummaryJSON(t, p1Facts), testSummaryJSON(t, p2Facts)}}
	c1 := compaction.NewSimpleCompactor(cfg, model1)

	out1, report1, err := c1.Compact(t.Context(), compaction.SessionInfo{
		ID:                  sess.ID,
		LatestUserRequestID: "g1-tail",
		RecallAvailable:     true,
	}, compaction.ContextMessagesFromAPI(rows1), 1)
	testutil.FailErr(t, "compact generation 1", err)
	if !report1.SessionCompacted || report1.Continuation == nil || model1.calls != 2 {
		t.Fatalf("unexpected gen1 compaction: report=%+v calls=%d", report1, model1.calls)
	}
	last1 := rows1[len(rows1)-1]
	testutil.FailErr(t, "persist gen1 view", st1.Compaction.PutCompactionView(t.Context(), sess.ID, store.CompactionView{
		Generation:        1,
		CoveredThroughOrd: last1.Ord,
		CoveredThroughID:  last1.ID,
		SourceSeq:         last1.Seq,
		Continuation:      report1.Continuation,
		Messages:          compaction.ContextMessagesToAPI(out1, nil),
	}))
	testutil.FailErr(t, "close db after gen1", sqlDB1.Close())

	// Reopen DB for Generation 2 and verify Generation 1 coverage survived reopen.
	sqlDB2 := testdbfixture.OpenPath(t, dbPath)
	st2 := store.NewSQL(sqlDB2)
	view1, ok, err := st2.Compaction.GetCompactionView(t.Context(), sess.ID)
	testutil.FailErr(t, "read gen1 view after reopen", err)
	if !ok || view1.Continuation == nil || view1.Continuation.Format != messageview.ContinuationFormat {
		t.Fatalf("gen1 view lost after reopen: ok=%v view=%+v", ok, view1)
	}
	if len(view1.Continuation.Summary.Facts) != 16 || view1.Continuation.SummaryThroughOrd != rows1[1].Ord {
		t.Fatalf("gen1 reopened summary = %+v", view1.Continuation)
	}

	// Append new messages for Generation 2; summarize with persisted gen1 continuation as input.
	testutil.FailErr(t, "append gen2 messages", st2.Transcript.AppendMessages(t.Context(), sess.ID,
		api.Message{ID: "g2-m3", Role: api.MessageRoleAssistant, Content: "gen2-p3 " + strings.Repeat("c", 1192)},
		api.Message{ID: "g2-tail", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Proceed.", ContextPinned: true},
	))
	rows2, err := st2.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read gen2 transcript", err)
	// Build generation 2 input: persisted gen1 projected messages + appended suffix rows.
	gen2Input := append(append([]api.Message(nil), view1.Messages...), rows2[len(rows1):]...)

	p3Facts := []string{"g2-p3-01", "g2-p3-02", "g2-p3-03", "g2-p3-04", "g2-p3-05", "g2-p3-06", "g2-p3-07", "g2-p3-08"}
	model2 := &scriptedSummaryModel{replies: []string{testSummaryJSON(t, p3Facts)}}
	c2 := compaction.NewSimpleCompactor(cfg, model2)

	out2, report2, err := c2.Compact(t.Context(), compaction.SessionInfo{
		ID:                  sess.ID,
		PriorContinuation:   view1.Continuation,
		LatestUserRequestID: "g2-tail",
		RecallAvailable:     true,
	}, compaction.ContextMessagesFromAPI(gen2Input), 1)
	testutil.FailErr(t, "compact generation 2", err)
	if !report2.SessionCompacted || report2.Continuation == nil || model2.calls != 1 {
		t.Fatalf("unexpected gen2 compaction: report=%+v calls=%d", report2, model2.calls)
	}
	last2 := rows2[len(rows2)-1]
	testutil.FailErr(t, "persist gen2 view", st2.Compaction.PutCompactionView(t.Context(), sess.ID, store.CompactionView{
		Generation:        2,
		CoveredThroughOrd: last2.Ord,
		CoveredThroughID:  last2.ID,
		SourceSeq:         last2.Seq,
		Continuation:      report2.Continuation,
		Messages:          compaction.ContextMessagesToAPI(out2, nil),
	}))
	testutil.FailErr(t, "close db after gen2", sqlDB2.Close())

	// Reopen DB again and verify surviving items, ranges, dispositions, and SummaryThroughOrd.
	sqlDB3 := testdbfixture.OpenPath(t, dbPath)
	st3 := store.NewSQL(sqlDB3)
	view2, ok, err := st3.Compaction.GetCompactionView(t.Context(), sess.ID)
	testutil.FailErr(t, "read gen2 view after reopen", err)
	if !ok || view2.Continuation == nil || view2.Generation != 2 || view2.Continuation.Format != messageview.ContinuationFormat {
		t.Fatalf("gen2 view lost after reopen: ok=%v view=%+v", ok, view2)
	}

	gotTexts := make([]string, len(view2.Continuation.Summary.Facts))
	for i, item := range view2.Continuation.Summary.Facts {
		gotTexts[i] = item.Text
	}
	wantTexts := append(append([]string(nil), p2Facts...), p3Facts...)
	if !slices.Equal(gotTexts, wantTexts) {
		t.Fatalf("reopened gen2 facts = %v, want %v", gotTexts, wantTexts)
	}
	for i := range 8 {
		if view2.Continuation.Summary.Facts[i].StartOrd != rows1[1].Ord || view2.Continuation.Summary.Facts[i].EndOrd != rows1[1].Ord {
			t.Fatalf("reopened p2 fact[%d] range = [%d,%d], want [%d,%d]", i, view2.Continuation.Summary.Facts[i].StartOrd, view2.Continuation.Summary.Facts[i].EndOrd, rows1[1].Ord, rows1[1].Ord)
		}
		if view2.Continuation.Summary.Facts[8+i].EndOrd != rows2[3].Ord {
			t.Fatalf("reopened p3 fact[%d] end_ord = %d, want %d", i, view2.Continuation.Summary.Facts[8+i].EndOrd, rows2[3].Ord)
		}
	}

	disps := make(map[string]string, len(view2.Continuation.Sources))
	for _, src := range view2.Continuation.Sources {
		disps[src.MessageID] = src.Disposition
	}
	if disps["g1-m1"] != "reference" || disps["g1-m2"] != "summary_and_reference" || disps["g2-m3"] != "summary_and_reference" {
		t.Fatalf("reopened gen2 dispositions = %+v, want g1-m1=reference g1-m2=summary_and_reference g2-m3=summary_and_reference", disps)
	}
	if view2.Continuation.SummaryThroughOrd != rows2[3].Ord {
		t.Fatalf("reopened gen2 SummaryThroughOrd = %d, want %d", view2.Continuation.SummaryThroughOrd, rows2[3].Ord)
	}
}

func findContinuationSourceByID(t *testing.T, sources []messageview.ContinuationSource, id string) messageview.ContinuationSource {
	t.Helper()
	for _, s := range sources {
		if s.MessageID == id {
			return s
		}
	}
	t.Fatalf("source %q not found in %+v", id, sources)
	return messageview.ContinuationSource{}
}

type splitSourceGenStep struct {
	sessID      string
	input       []api.Message
	lastRow     api.Message
	prior       *messageview.Continuation
	latestReqID string
	generation  int
	replies     []string
}

func compactPersistAndReopenView(
	t *testing.T,
	dbPath string,
	st *store.Repositories,
	sqlDB interface{ Close() error },
	cfg compaction.CompactionConfig,
	step splitSourceGenStep,
) (*store.Repositories, interface{ Close() error }, *store.CompactionView) {
	t.Helper()
	model := &scriptedSummaryModel{replies: step.replies}
	out, report, err := compaction.NewSimpleCompactor(cfg, model).Compact(t.Context(), compaction.SessionInfo{
		ID:                  step.sessID,
		PriorContinuation:   step.prior,
		LatestUserRequestID: step.latestReqID,
		RecallAvailable:     true,
	}, compaction.ContextMessagesFromAPI(step.input), 1)
	testutil.FailErr(t, fmt.Sprintf("compact gen%d", step.generation), err)
	if !report.SessionCompacted || report.Continuation == nil || model.calls != len(step.replies) {
		t.Fatalf("unexpected gen%d compaction: report=%+v calls=%d want=%d", step.generation, report, model.calls, len(step.replies))
	}
	testutil.FailErr(t, fmt.Sprintf("persist gen%d view", step.generation), st.Compaction.PutCompactionView(t.Context(), step.sessID, store.CompactionView{
		Generation:        step.generation,
		CoveredThroughOrd: step.lastRow.Ord,
		CoveredThroughID:  step.lastRow.ID,
		SourceSeq:         step.lastRow.Seq,
		Continuation:      report.Continuation,
		Messages:          compaction.ContextMessagesToAPI(out, nil),
	}))
	testutil.FailErr(t, fmt.Sprintf("close db after gen%d", step.generation), sqlDB.Close())

	reopenedDB := testdbfixture.OpenPath(t, dbPath)
	reopenedStore := store.NewSQL(reopenedDB)
	view, ok, err := reopenedStore.Compaction.GetCompactionView(t.Context(), step.sessID)
	testutil.FailErr(t, fmt.Sprintf("read gen%d view after reopen", step.generation), err)
	if !ok || view == nil || view.Continuation == nil {
		t.Fatalf("gen%d view after reopen = %+v (ok=%v)", step.generation, view, ok)
	}
	return reopenedStore, reopenedDB, view
}

func TestSummaryOversizedSplitSourceDowngradesAcrossSQLiteReopen(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "split-source-downgrade.db")

	sqlDB1 := testdbfixture.OpenPath(t, dbPath)
	testdbseed.InsertProjectRoot(t, sqlDB1, testdbseed.DefaultProjectID, dir)
	st1 := store.NewSQL(sqlDB1)

	sess, err := st1.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	// One oversized row split across 3 actual pages (all with [1,1], distinct PageIDs 1, 2, 3).
	testutil.FailErr(t, "append gen1 messages", st1.Transcript.AppendMessages(t.Context(), sess.ID,
		api.Message{ID: "big-row", Role: api.MessageRoleAssistant, Content: strings.Repeat("x", 3000)},
		api.Message{ID: "g1-tail", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Continue.", ContextPinned: true},
	))
	rows1, err := st1.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read gen1 transcript", err)

	cfg := compaction.DefaultCompactionConfig()
	cfg.Enabled = true
	cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 64000})
	cfg.KeepRecentMessages = 1
	cfg.SessionMinSavingsTokens = 1
	cfg.ChunkTokenThreshold = 1_000_000
	cfg.SummaryInputTokens = 550
	cfg.SummaryMessageTokens = 400
	cfg.ChunkMaxPerPass = 8

	p1 := []string{"p1-01", "p1-02", "p1-03", "p1-04", "p1-05"}
	p2 := []string{"p2-01", "p2-02", "p2-03", "p2-04", "p2-05"}
	p3 := []string{"p3-01", "p3-02", "p3-03", "p3-04", "p3-05"}
	st2, sqlDB2, view1 := compactPersistAndReopenView(t, dbPath, st1, sqlDB1, cfg, splitSourceGenStep{
		sessID: sess.ID, input: rows1, lastRow: rows1[len(rows1)-1], latestReqID: "g1-tail", generation: 1,
		replies: []string{testSummaryJSON(t, p1), testSummaryJSON(t, p2), testSummaryJSON(t, p3)},
	})
	if view1.Continuation.NextSummaryPageID != 4 {
		t.Fatalf("gen1 view after reopen = %+v", view1)
	}
	big1 := findContinuationSourceByID(t, view1.Continuation.Sources, "big-row")
	if big1.Disposition != "summary_and_reference" || !big1.SummaryComplete || !slices.Equal(big1.SummaryPages, []uint64{1, 2, 3}) {
		t.Fatalf("reopened gen1 big-row = %+v, want summary_and_reference pages [1,2,3]", big1)
	}

	// Generation 2: 1 new page (PageID 4) returns 6 facts (15+6=21 -> 16), evicting all 5 PageID-1 items
	// while PageID 2 and 3 survive -> big-row must downgrade to partial_summary_and_reference.
	testutil.FailErr(t, "append gen2 messages", st2.Transcript.AppendMessages(t.Context(), sess.ID,
		api.Message{ID: "g2-row", Role: api.MessageRoleAssistant, Content: strings.Repeat("y", 900)},
		api.Message{ID: "g2-tail", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Next.", ContextPinned: true},
	))
	rows2, err := st2.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read gen2 transcript", err)
	gen2Input := append(append([]api.Message(nil), view1.Messages...), rows2[len(rows1):]...)
	p4 := []string{"p4-01", "p4-02", "p4-03", "p4-04", "p4-05", "p4-06"}
	st3, sqlDB3, view2 := compactPersistAndReopenView(t, dbPath, st2, sqlDB2, cfg, splitSourceGenStep{
		sessID: sess.ID, input: gen2Input, lastRow: rows2[len(rows2)-1], prior: view1.Continuation, latestReqID: "g2-tail", generation: 2,
		replies: []string{testSummaryJSON(t, p4)},
	})
	if view2.Continuation.NextSummaryPageID != 5 {
		t.Fatalf("gen2 view after reopen = %+v", view2)
	}
	big2 := findContinuationSourceByID(t, view2.Continuation.Sources, "big-row")
	if big2.Disposition != "partial_summary_and_reference" || big2.SummaryComplete || !slices.Equal(big2.SummaryPages, []uint64{2, 3}) {
		t.Fatalf("reopened gen2 big-row = %+v, want partial_summary_and_reference pages [2,3]", big2)
	}

	// Generation 3: 2 new pages (PageID 5 & 6) returning 8+8=16 facts evict all PageID 2, 3, 4 items
	// -> big-row must downgrade to reference with no surviving pages.
	testutil.FailErr(t, "append gen3 messages", st3.Transcript.AppendMessages(t.Context(), sess.ID,
		api.Message{ID: "g3-row-a", Role: api.MessageRoleAssistant, Content: strings.Repeat("z", 980)},
		api.Message{ID: "g3-row-b", Role: api.MessageRoleAssistant, Content: strings.Repeat("w", 900)},
		api.Message{ID: "g3-tail", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Finish.", ContextPinned: true},
	))
	rows3, err := st3.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read gen3 transcript", err)
	gen3Input := append(append([]api.Message(nil), view2.Messages...), rows3[len(rows2):]...)
	p5 := []string{"p5-01", "p5-02", "p5-03", "p5-04", "p5-05", "p5-06", "p5-07", "p5-08"}
	p6 := []string{"p6-01", "p6-02", "p6-03", "p6-04", "p6-05", "p6-06", "p6-07", "p6-08"}
	_, sqlDB4, view3 := compactPersistAndReopenView(t, dbPath, st3, sqlDB3, cfg, splitSourceGenStep{
		sessID: sess.ID, input: gen3Input, lastRow: rows3[len(rows3)-1], prior: view2.Continuation, latestReqID: "g3-tail", generation: 3,
		replies: []string{testSummaryJSON(t, p5), testSummaryJSON(t, p6)},
	})
	defer func() { _ = sqlDB4.Close() }()
	if view3.Generation != 3 || view3.Continuation.NextSummaryPageID != 7 {
		t.Fatalf("gen3 view after reopen = %+v", view3)
	}
	big3 := findContinuationSourceByID(t, view3.Continuation.Sources, "big-row")
	if big3.Disposition != "reference" || big3.SummaryComplete || len(big3.SummaryPages) != 0 {
		t.Fatalf("reopened gen3 big-row = %+v, want reference with no surviving pages", big3)
	}
	g2Row := findContinuationSourceByID(t, view3.Continuation.Sources, "g2-row")
	if g2Row.Disposition != "reference" || len(g2Row.SummaryPages) != 0 {
		t.Fatalf("reopened gen3 g2-row = %+v, want reference", g2Row)
	}
	g3a := findContinuationSourceByID(t, view3.Continuation.Sources, "g3-row-a")
	g3b := findContinuationSourceByID(t, view3.Continuation.Sources, "g3-row-b")
	if g3a.Disposition != "summary_and_reference" || g3b.Disposition != "summary_and_reference" {
		t.Fatalf("reopened gen3 g3 rows = %+v, %+v", g3a, g3b)
	}
	if view3.Continuation.SummaryThroughOrd != rows3[len(rows3)-2].Ord {
		t.Fatalf("reopened gen3 SummaryThroughOrd = %d, want %d", view3.Continuation.SummaryThroughOrd, rows3[len(rows3)-2].Ord)
	}
}
