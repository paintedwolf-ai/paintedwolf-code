package history

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/limits"
	"github.com/lycaon/lycaon/internal/session/limits/limitstest"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPreviousContinuationFormatRejectedAndRebuiltOnce(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	database := testdbfixture.Open(t, "previous-continuation-format.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	st := store.NewSQL(database)

	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	seed := make([]api.Message, 0, 12)
	exitCode := 0
	for i := range 6 {
		callID := fmt.Sprintf("call-%d", i)
		rcptID := fmt.Sprintf("rcpt-%d", i)
		seed = append(seed,
			api.Message{
				ID:        fmt.Sprintf("asst-%d", i),
				Role:      api.MessageRoleAssistant,
				Content:   fmt.Sprintf("Observation %d: %s", i, strings.Repeat("details ", 420)),
				ToolCalls: []api.ToolCall{{ID: callID, Name: "command"}},
			},
			api.Message{
				ID:              fmt.Sprintf("tool-%d", i),
				Role:            api.MessageRoleTool,
				EvidenceHandles: []string{fmt.Sprintf("command#%d", i+1)},
				ToolResult: &api.ToolResult{
					ToolCallID:     callID,
					Tool:           "command",
					Outcome:        api.ToolResultOutcomeCompleted,
					Content:        fmt.Sprintf("Output %d: %s", i, strings.Repeat("verified ", 80)),
					Invocation:     &api.InvocationReceipt{ID: rcptID, ToolCallID: callID, Invoked: true, Status: "completed", SourceVerdict: "passed"},
					CommandProgram: &api.CommandProgramReceipt{ID: fmt.Sprintf("prog-%d", i), ParentReceiptID: rcptID, State: "completed", StatusCode: &exitCode},
				},
			},
		)
	}
	testutil.FailErr(t, "append canonical history", st.Transcript.AppendMessages(t.Context(), sess.ID, seed...))
	rows, err := st.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read canonical history", err)
	last := rows[len(rows)-1]

	previousView := store.CompactionView{
		Generation:        1,
		CoveredThroughOrd: last.Ord,
		CoveredThroughID:  last.ID,
		SourceSeq:         last.Seq,
		Continuation: &messageview.Continuation{
			Format:     messageview.ContinuationFormat - 1,
			ThroughOrd: rows[len(rows)-3].Ord,
			Reason:     "summarized",
		},
		Messages: []api.Message{
			{
				ID:                   "stale-cp",
				Role:                 api.MessageRoleUser,
				Content:              "Prior conversation compacted.",
				CompactionCheckpoint: true,
				ContentParts:         []api.MessageContentPart{{Content: "Prior conversation compacted.", Source: "compaction"}},
			},
			{
				ID:           "stale-summary",
				Role:         api.MessageRoleAssistant,
				Content:      "stale format summary",
				ContentParts: []api.MessageContentPart{{Content: "stale format summary", Source: api.ContentSourceCompactionSummary}},
			},
		},
	}
	testutil.FailErr(t, "seed previous format view", st.Compaction.PutCompactionView(t.Context(), sess.ID, previousView))

	if _, ok, err := st.Compaction.GetCompactionView(t.Context(), sess.ID); err != nil || ok {
		t.Fatalf("previous format view was not rejected on read: ok=%v err=%v", ok, err)
	}

	cfg := compaction.DefaultCompactionConfig()
	cfg.Enabled = true
	cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 8000, TriggerPct: 50, HardCeilingPct: 50, TargetPct: 15})
	cfg.KeepRecentMessages = 2
	cfg.MessageSlice = 4

	summarizer := &countingSynthesisModel{}
	newService := func(repo *store.Repositories) *Service {
		workspace := sessionscope.New(repo.Sessions)
		svc := New(repo.Sessions, repo.Transcript, repo.Compaction, lifecycle.New(repo.Sessions), workspace, limits.New(settings.DefaultSessionLimits(), workspace), nil, func(context.Context, *api.Session) bool { return true })
		svc.SetDataDir(t.TempDir())
		svc.SetCompactor(compaction.NewSimpleCompactor(cfg, summarizer))
		t.Cleanup(func() { _ = svc.Runner.WaitContext(context.Background()) })
		return svc
	}

	// First read + schedule: previous format view is rejected and rebuilt once.
	st1 := store.NewSQL(database)
	svc1 := newService(st1)
	sess1, err := st1.Sessions.Get(t.Context(), sess.ID)
	testutil.FailErr(t, "load session for rebuild", err)

	loaded1, err := svc1.Load(t.Context(), sess1)
	testutil.FailErr(t, "load canonical fallback", err)
	if len(loaded1) == 0 || loaded1[0].ID == "stale-cp" {
		t.Fatalf("expected canonical fallback on previous format view, got first=%+v", loaded1[0])
	}

	svc1.Schedule(t.Context(), sess1)
	testutil.FailErr(t, "wait for compaction", svc1.Runner.WaitContext(t.Context()))
	testutil.FailErr(t, "wait synthesis after rebuild", svc1.Runner.WaitContext(t.Context()))

	rebuilt, ok, err := st1.Compaction.GetCompactionView(t.Context(), sess.ID)
	testutil.FailErr(t, "read rebuilt view", err)
	if !ok || rebuilt.Continuation == nil {
		t.Fatalf("expected rebuilt view, got ok=%v view=%+v", ok, rebuilt)
	}
	if rebuilt.Continuation.Format != messageview.ContinuationFormat {
		t.Fatalf("rebuilt format = %d, want %d", rebuilt.Continuation.Format, messageview.ContinuationFormat)
	}
	if rebuilt.Generation <= previousView.Generation {
		t.Fatalf("rebuilt generation = %d, want > %d", rebuilt.Generation, previousView.Generation)
	}
	callsAfterRebuild := summarizer.calls.Load()
	if callsAfterRebuild == 0 {
		t.Fatal("expected rebuilt view to run synthesis")
	}

	// Second read + schedule: rebuilt view is reused without rebuilding again.
	st2 := store.NewSQL(database)
	svc2 := newService(st2)
	sess2, err := st2.Sessions.Get(t.Context(), sess.ID)
	testutil.FailErr(t, "load session for second read", err)
	genAfterRebuild := sess2.CompactionGeneration

	reused, ok, err := st2.Compaction.GetCompactionView(t.Context(), sess.ID)
	testutil.FailErr(t, "second read of rebuilt view", err)
	if !ok || reused.Generation != genAfterRebuild || reused.Continuation == nil || reused.Continuation.Format != messageview.ContinuationFormat {
		t.Fatalf("second read did not reuse rebuilt view: ok=%v view=%+v", ok, reused)
	}

	svc2.Schedule(t.Context(), sess2)
	testutil.FailErr(t, "wait for compaction", svc2.Runner.WaitContext(t.Context()))
	testutil.FailErr(t, "wait synthesis on second read", svc2.Runner.WaitContext(t.Context()))

	sessAfterSecond, err := st2.Sessions.Get(t.Context(), sess.ID)
	testutil.FailErr(t, "reload session after second read", err)
	if sessAfterSecond.CompactionGeneration != genAfterRebuild {
		t.Fatalf("second read rebuilt view: generation changed %d -> %d", genAfterRebuild, sessAfterSecond.CompactionGeneration)
	}
	if summarizer.calls.Load() != callsAfterRebuild {
		t.Fatalf("second read invoked summarizer again: calls %d -> %d", callsAfterRebuild, summarizer.calls.Load())
	}
}
