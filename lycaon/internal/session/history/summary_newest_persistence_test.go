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
