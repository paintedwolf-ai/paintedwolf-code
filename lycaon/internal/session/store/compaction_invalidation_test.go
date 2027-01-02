package store

import (
	"fmt"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCompactionRevisionLagRebuildsWithoutChangingHistory(t *testing.T) {

	database := testdbfixture.Open(t, "revision-gap.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	st := NewSQL(database)

	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	if err := st.Compaction.PutCompactionView(t.Context(), sess.ID, CompactionView{Generation: 1, Messages: make([]api.Message, messageview.MaxCompactionRows+1)}); err == nil {
		t.Fatal("published an unbounded projection")
	}
	testutil.FailErr(t, "append boundary", st.Transcript.AppendMessages(t.Context(), sess.ID, api.Message{ID: "boundary", Role: api.MessageRoleAssistant, Content: "recorded"}))
	rows, err := st.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read boundary", err)
	view := CompactionView{Generation: 1, CoveredThroughOrd: rows[0].Ord, CoveredThroughID: rows[0].ID, SourceSeq: rows[0].Seq}
	testutil.FailErr(t, "publish view", st.Compaction.PutCompactionView(t.Context(), sess.ID, view))
	suffix := make([]api.Message, messageview.MaxCompactionRevisionLag+1)
	for i := range suffix {
		suffix[i] = api.Message{ID: fmt.Sprintf("suffix-%d", i), Role: api.MessageRoleAssistant, Content: "later"}
	}
	testutil.FailErr(t, "append suffix", st.Transcript.AppendMessages(t.Context(), sess.ID, suffix...))
	current, err := st.Compaction.CompactionViewCurrent(t.Context(), sess.ID, view.CoveredThroughOrd, view.CoveredThroughID, view.SourceSeq)
	testutil.FailErr(t, "validate lagged view", err)
	if current {
		t.Fatal("lagged projection remained eligible for source validation")
	}
	view.Generation++
	if err := st.Compaction.PutCompactionView(t.Context(), sess.ID, view); err == nil {
		t.Fatal("published projection beyond the revision budget")
	}
	rows, err = st.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read canonical history", err)
	if len(rows) != len(suffix)+1 || rows[0].Content != "recorded" {
		t.Fatal("projection rebuild changed canonical history")
	}

}

func TestContinuationCopiesSlices(t *testing.T) {
	sessionStore := newSQLTestStore(t)
	sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	record := &messageview.Continuation{Format: messageview.ContinuationFormat, Summary: messageview.ContinuationSummary{Facts: []messageview.ContinuationSummaryItem{{Text: "accepted", StartOrd: 1, EndOrd: 1}}}, Sources: []messageview.ContinuationSource{{Handles: []string{"read#1"}}}}
	testutil.FailErr(t, "publish continuation", sessionStore.Compaction.PutCompactionView(t.Context(), sess.ID, CompactionView{Generation: 1, Continuation: record}))
	record.Summary.Facts[0].Text = "changed"
	view, _, err := sessionStore.Compaction.GetCompactionView(t.Context(), sess.ID)
	testutil.FailErr(t, "read continuation", err)
	view.Continuation.Sources[0].Handles[0] = "changed"
	view, _, err = sessionStore.Compaction.GetCompactionView(t.Context(), sess.ID)
	testutil.FailErr(t, "reread continuation", err)
	if view.Continuation.Summary.Facts[0].Text != "accepted" || view.Continuation.Sources[0].Handles[0] != "read#1" {
		t.Fatal("consumer mutated the stored continuation")
	}
}

func TestCompactionViewFollowsWhatAWriteChanges(t *testing.T) {
	st := newSQLTestStore(t)
	ctx := t.Context()
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	result := api.Message{ID: "result", Role: api.MessageRoleTool, Content: "original", ToolResult: &api.ToolResult{ToolCallID: "call", Tool: "command", Content: "original"}}
	otherResult := api.Message{ID: "other", Role: api.MessageRoleTool, Content: "other", ToolResult: &api.ToolResult{ToolCallID: "other", Tool: "command", Content: "other"}}
	testutil.FailErr(t, "append history", st.Transcript.AppendMessages(ctx, sess.ID,
		api.Message{ID: "first", Role: api.MessageRoleUser, Content: "request"}, otherResult, result,
		api.Message{ID: "suffix", Role: api.MessageRoleAssistant, Content: "new reply"}))
	rows, err := st.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "get history", err)
	testutil.FailErr(t, "publish view", st.Compaction.PutCompactionView(ctx, sess.ID, CompactionView{
		Generation: 1, CoveredThroughOrd: rows[2].Ord, CoveredThroughID: rows[2].ID, SourceSeq: rows[2].Seq,
		Messages: []api.Message{{ID: "summary", Role: api.MessageRoleSystem, Content: "summary"}},
	}))
	stage := PendingCompactionEnrichment{
		SourceGeneration: 1, EpisodeID: "episode", ChunkRevision: 1, CoveredThroughOrd: rows[2].Ord, CoveredThroughID: rows[2].ID,
		SourceSeq: rows[2].Seq, Messages: []api.Message{{ID: "summary", Role: api.MessageRoleSystem, Content: "staged"}},
	}
	staged, err := st.Compaction.StagePendingCompactionEnrichment(ctx, sess.ID, stage)
	testutil.FailErr(t, "stage enrichment", err)
	if !staged {
		t.Fatal("the enrichment was not staged")
	}
	update := func(msg api.Message) func() error {
		return func() error { _, err := replaceMessage(ctx, st.Transcript, sess.ID, msg.ID, msg); return err }
	}
	filesChanged := true
	effects, corrected := result, result
	effects.ToolResult = &api.ToolResult{ToolCallID: "call", Tool: "command", Content: "original", FilesChanged: &filesChanged}
	corrected.Content = "corrected"
	corrected.ToolResult = &api.ToolResult{ToolCallID: "call", Tool: "command", Content: "corrected"}
	correctedEffects := corrected
	correctedEffects.ToolResult = &api.ToolResult{ToolCallID: "call", Tool: "command", Content: "corrected", FilesChanged: &filesChanged}
	otherEffects := otherResult
	otherEffects.ToolResult = &api.ToolResult{ToolCallID: "other", Tool: "command", Content: "other", FilesChanged: &filesChanged}
	for _, step := range []struct {
		name            string
		write           func() error
		stored, current bool
		changed         []string
	}{
		{"uncovered row", update(api.Message{ID: "suffix", Role: api.MessageRoleAssistant, Content: "updated"}), true, true, nil},
		{"late effects", update(effects), true, true, nil},
		{"covered text", update(corrected), true, false, []string{"result"}},
		{"effects after an edit", update(correctedEffects), true, false, []string{"result"}},
		{"effects of another row after an edit", update(otherEffects), true, false, []string{"other", "result"}},
		{"redaction", func() error {
			_, _, err := st.Transcript.RescreenMessage(ctx, sess.ID, "first", func(msg *api.Message) (bool, error) {
				msg.Content = "[REDACTED]"
				return true, nil
			})
			return err
		}, false, false, nil},
	} {
		testutil.FailErr(t, step.name, step.write())
		view, stored, err := st.Compaction.GetCompactionView(ctx, sess.ID)
		testutil.FailErr(t, "read view", err)
		pending, pendingStored, err := st.Compaction.GetPendingCompactionEnrichment(ctx, sess.ID)
		testutil.FailErr(t, "read staged enrichment", err)
		if stored != step.stored || pendingStored != step.stored {
			t.Fatalf("%s: view stored = %v, stage stored = %v, want %v", step.name, stored, pendingStored, step.stored)
		}
		if !stored {
			continue
		}
		if pending.SourceSeq != view.SourceSeq {
			t.Fatalf("%s: stage follows revision %d, view %d", step.name, pending.SourceSeq, view.SourceSeq)
		}
		current, err := st.Compaction.CompactionViewCurrent(ctx, sess.ID, view.CoveredThroughOrd, view.CoveredThroughID, view.SourceSeq)
		testutil.FailErr(t, "check view", err)
		changed, intact, err := st.Compaction.CompactionSourceChanges(ctx, sess.ID, *view)
		testutil.FailErr(t, "list changes", err)
		if current != step.current || !intact || !slices.Equal(changed, step.changed) {
			t.Fatalf("%s: current = %v, intact = %v, changed = %v", step.name, current, intact, changed)
		}
	}
}

func TestOlderContinuationRebuildsFromCanonicalRows(t *testing.T) {
	database := testdbfixture.Open(t, "older-continuation.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	st := NewSQL(database)
	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "write canonical report", st.Transcript.AppendMessages(t.Context(), sess.ID,
		api.Message{ID: "report", Role: api.MessageRoleAssistant, Kind: api.MessageKindCompletionReport, Content: "Canonical report"}))
	rows, err := st.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read source for older view", err)
	report := rows[0]
	view := CompactionView{
		Generation: 1, CoveredThroughOrd: report.Ord, CoveredThroughID: report.ID, SourceSeq: report.Seq,
		Continuation: &messageview.Continuation{Format: messageview.ContinuationFormat - 1},
	}
	testutil.FailErr(t, "seed older ephemeral view", st.Compaction.PutCompactionView(t.Context(), sess.ID, view))
	if _, ok, err := st.Compaction.GetCompactionView(t.Context(), sess.ID); err != nil || ok {
		t.Fatalf("older view was not invalidated: exists %t, error %v", ok, err)
	}
	current, err := st.Transcript.GetMessage(t.Context(), sess.ID, report.ID)
	testutil.FailErr(t, "read canonical report after view invalidation", err)
	if current.Content != report.Content || current.Seq != report.Seq {
		t.Fatalf("canonical report changed: %+v", current)
	}
	view.Generation++
	view.Continuation.Format = messageview.ContinuationFormat
	testutil.FailErr(t, "publish rebuilt view", st.Compaction.PutCompactionView(t.Context(), sess.ID, view))
	if _, ok, err := st.Compaction.GetCompactionView(t.Context(), sess.ID); err != nil || !ok {
		t.Fatalf("rebuilt view was not readable: exists %t, error %v", ok, err)
	}
}

func TestLegacyStringArrayContinuationFormatRejectedWithoutDecodeError(t *testing.T) {
	database := testdbfixture.Open(t, "legacy-string-continuation.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	st := NewSQL(database)
	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "append row", st.Transcript.AppendMessages(t.Context(), sess.ID,
		api.Message{ID: "m1", Role: api.MessageRoleAssistant, Content: "recorded"}))
	rows, err := st.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read row", err)
	legacyJSON := `{"format":1,"messages":[],"continuation":{"format":4,"through_ord":1,"summary_through_ord":1,"summary":{"facts":["legacy string fact"],"completed":[],"reacquire":[]}}}`
	testutil.FailErr(t, "seed legacy format-4 view", db.New(database).UpsertCompactionView(t.Context(), db.UpsertCompactionViewParams{
		SessionID:               sess.ID,
		Generation:              1,
		ViewJson:                legacyJSON,
		CoveredThroughOrd:       rows[0].Ord,
		CoveredThroughMessageID: db.NullString(rows[0].ID),
		SourceSeq:               rows[0].Seq,
		CreatedAt:               "2026-01-01T00:00:00Z",
	}))
	if _, ok, err := st.Compaction.GetCompactionView(t.Context(), sess.ID); err != nil || ok {
		t.Fatalf("legacy format-4 view was not cleanly rejected: ok=%t err=%v", ok, err)
	}
}
