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
	cfg.ModelContextWindow = 64000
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
	cfg.ModelContextWindow = 64000
	cfg.KeepRecentMessages = 1
	cfg.SessionMinSavingsTokens = 1
	cfg.ChunkTokenThreshold = 1_000_000
	cfg.SummaryInputTokens = 550
	cfg.SummaryMessageTokens = 400
	cfg.ChunkMaxPerPass = 8

	p1 := []string{"p1-01", "p1-02", "p1-03", "p1-04", "p1-05"}
	p2 := []string{"p2-01", "p2-02", "p2-03", "p2-04", "p2-05"}
	p3 := []string{"p3-01", "p3-02", "p3-03", "p3-04", "p3-05"}
	model1 := &scriptedSummaryModel{replies: []string{testSummaryJSON(t, p1), testSummaryJSON(t, p2), testSummaryJSON(t, p3)}}
	out1, report1, err := compaction.NewSimpleCompactor(cfg, model1).Compact(t.Context(), compaction.SessionInfo{
		ID:                  sess.ID,
		LatestUserRequestID: "g1-tail",
		RecallAvailable:     true,
	}, compaction.ContextMessagesFromAPI(rows1), 1)
	testutil.FailErr(t, "compact gen1 3-page split source", err)
	if !report1.SessionCompacted || report1.Continuation == nil || model1.calls != 3 {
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

	// Reopen DB #1: big-row must be complete summary_and_reference with pages [1,2,3].
	sqlDB2 := testdbfixture.OpenPath(t, dbPath)
	st2 := store.NewSQL(sqlDB2)
	view1, ok, err := st2.Compaction.GetCompactionView(t.Context(), sess.ID)
	testutil.FailErr(t, "read gen1 view after reopen", err)
	if !ok || view1.Continuation == nil || view1.Continuation.NextSummaryPageID != 4 {
		t.Fatalf("gen1 view after reopen = %+v", view1)
	}
	sourceByID := func(sources []messageview.ContinuationSource, id string) messageview.ContinuationSource {
		for _, s := range sources {
			if s.MessageID == id {
				return s
			}
		}
		t.Fatalf("source %q not found in %+v", id, sources)
		return messageview.ContinuationSource{}
	}
	big1 := sourceByID(view1.Continuation.Sources, "big-row")
	if big1.Disposition != "summary_and_reference" || !big1.SummaryComplete || !slices.Equal(big1.SummaryPages, []uint64{1, 2, 3}) {
		t.Fatalf("reopened gen1 big-row = %+v, want summary_and_reference pages [1,2,3]", big1)
	}

	// Generation 2: 1 new page (PageID 4) returns 6 facts (15+6=21 -> 16), evicting all 5 PageID-1 items
	// while PageID 2 and 3 survive -> big-row must downgrade to partial_summary_and_reference!
	testutil.FailErr(t, "append gen2 messages", st2.Transcript.AppendMessages(t.Context(), sess.ID,
		api.Message{ID: "g2-row", Role: api.MessageRoleAssistant, Content: strings.Repeat("y", 900)},
		api.Message{ID: "g2-tail", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Next.", ContextPinned: true},
	))
	rows2, err := st2.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read gen2 transcript", err)
	gen2Input := append(append([]api.Message(nil), view1.Messages...), rows2[len(rows1):]...)

	p4 := []string{"p4-01", "p4-02", "p4-03", "p4-04", "p4-05", "p4-06"}
	model2 := &scriptedSummaryModel{replies: []string{testSummaryJSON(t, p4)}}
	out2, report2, err := compaction.NewSimpleCompactor(cfg, model2).Compact(t.Context(), compaction.SessionInfo{
		ID:                  sess.ID,
		PriorContinuation:   view1.Continuation,
		LatestUserRequestID: "g2-tail",
		RecallAvailable:     true,
	}, compaction.ContextMessagesFromAPI(gen2Input), 1)
	testutil.FailErr(t, "compact gen2 partial eviction", err)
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

	// Reopen DB #2: big-row must be partial_summary_and_reference with pages [2,3].
	sqlDB3 := testdbfixture.OpenPath(t, dbPath)
	st3 := store.NewSQL(sqlDB3)
	view2, ok, err := st3.Compaction.GetCompactionView(t.Context(), sess.ID)
	testutil.FailErr(t, "read gen2 view after reopen", err)
	if !ok || view2.Continuation == nil || view2.Continuation.NextSummaryPageID != 5 {
		t.Fatalf("gen2 view after reopen = %+v", view2)
	}
	big2 := sourceByID(view2.Continuation.Sources, "big-row")
	if big2.Disposition != "partial_summary_and_reference" || big2.SummaryComplete || !slices.Equal(big2.SummaryPages, []uint64{2, 3}) {
		t.Fatalf("reopened gen2 big-row = %+v, want partial_summary_and_reference pages [2,3]", big2)
	}

	// Generation 3: 2 new pages (PageID 5 & 6) returning 8+8=16 facts evict all PageID 2, 3, 4 items
	// -> big-row must downgrade to reference with no surviving pages!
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
	model3 := &scriptedSummaryModel{replies: []string{testSummaryJSON(t, p5), testSummaryJSON(t, p6)}}
	out3, report3, err := compaction.NewSimpleCompactor(cfg, model3).Compact(t.Context(), compaction.SessionInfo{
		ID:                  sess.ID,
		PriorContinuation:   view2.Continuation,
		LatestUserRequestID: "g3-tail",
		RecallAvailable:     true,
	}, compaction.ContextMessagesFromAPI(gen3Input), 1)
	testutil.FailErr(t, "compact gen3 full eviction", err)
	if !report3.SessionCompacted || report3.Continuation == nil || model3.calls != 2 {
		t.Fatalf("unexpected gen3 compaction: report=%+v calls=%d", report3, model3.calls)
	}
	last3 := rows3[len(rows3)-1]
	testutil.FailErr(t, "persist gen3 view", st3.Compaction.PutCompactionView(t.Context(), sess.ID, store.CompactionView{
		Generation:        3,
		CoveredThroughOrd: last3.Ord,
		CoveredThroughID:  last3.ID,
		SourceSeq:         last3.Seq,
		Continuation:      report3.Continuation,
		Messages:          compaction.ContextMessagesToAPI(out3, nil),
	}))
	testutil.FailErr(t, "close db after gen3", sqlDB3.Close())

	// Reopen DB #3: big-row and g2-row are now reference; g3-row-a and g3-row-b are summary_and_reference.
	sqlDB4 := testdbfixture.OpenPath(t, dbPath)
	st4 := store.NewSQL(sqlDB4)
	view3, ok, err := st4.Compaction.GetCompactionView(t.Context(), sess.ID)
	testutil.FailErr(t, "read gen3 view after reopen", err)
	if !ok || view3.Continuation == nil || view3.Generation != 3 || view3.Continuation.NextSummaryPageID != 7 {
		t.Fatalf("gen3 view after reopen = %+v", view3)
	}
	big3 := sourceByID(view3.Continuation.Sources, "big-row")
	if big3.Disposition != "reference" || big3.SummaryComplete || len(big3.SummaryPages) != 0 {
		t.Fatalf("reopened gen3 big-row = %+v, want reference with no surviving pages", big3)
	}
	g2Row := sourceByID(view3.Continuation.Sources, "g2-row")
	if g2Row.Disposition != "reference" || len(g2Row.SummaryPages) != 0 {
		t.Fatalf("reopened gen3 g2-row = %+v, want reference", g2Row)
	}
	g3a := sourceByID(view3.Continuation.Sources, "g3-row-a")
	g3b := sourceByID(view3.Continuation.Sources, "g3-row-b")
	if g3a.Disposition != "summary_and_reference" || g3b.Disposition != "summary_and_reference" {
		t.Fatalf("reopened gen3 g3 rows = %+v, %+v", g3a, g3b)
	}
	if view3.Continuation.SummaryThroughOrd != rows3[len(rows3)-2].Ord {
		t.Fatalf("reopened gen3 SummaryThroughOrd = %d, want %d", view3.Continuation.SummaryThroughOrd, rows3[len(rows3)-2].Ord)
	}
}
