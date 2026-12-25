package history

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/session/limits/limitstest"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type recordingCompactor struct {
	compaction.ContextCompactor
	seen []compaction.ContextMessage
}

func (r *recordingCompactor) Compact(_ context.Context, _ compaction.SessionInfo, messages []compaction.ContextMessage, _ int) ([]compaction.ContextMessage, compaction.CompactionReport, error) {
	r.seen = append([]compaction.ContextMessage(nil), messages...)
	return messages, compaction.CompactionReport{
		TokensBefore: compaction.EstimateMessagesTokens(messages),
		TokensAfter:  compaction.EstimateMessagesTokens(messages),
	}, nil
}

func TestForceCompactPreservesSingleCopyMidTurnNoteInput(t *testing.T) {
	cfg := compaction.DefaultCompactionConfig()

	t.Run("present carrier drops derived note", func(t *testing.T) {
		mgr, data := newCompactionManager(t, cfg)
		rec := &recordingCompactor{ContextCompactor: mgr.Compactor}
		mgr.SetCompactor(rec)

		ctx := t.Context()
		sess, err := data.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create session", err)

		carrierID := "carrier-present"
		derivedID := api.MidTurnNoteID(carrierID)
		noteText := "Dispatching a worker to verify the build pipeline."
		testutil.FailErr(t, "append messages", data.Transcript.AppendMessages(ctx, sess.ID,
			api.Message{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "build it"},
			api.Message{ID: carrierID, Role: api.MessageRoleAssistant, Content: noteText, ToolCalls: []api.ToolCall{{ID: "tc1", Name: "task"}}},
			api.Message{ID: derivedID, Role: api.MessageRoleAssistant, Kind: api.MessageKindAgentNote, Content: noteText},
			api.Message{ID: "tr1", Role: api.MessageRoleTool, Content: `{"status":"enqueued"}`, ToolResult: &api.ToolResult{Tool: "task", ToolCallID: "tc1"}},
		))

		_, err = mgr.ForceCompact(ctx, sess.ID)
		testutil.FailErr(t, "ForceCompact", err)

		carrierSeen, derivedSeen := 0, 0
		for _, msg := range rec.seen {
			if msg.ID == carrierID {
				carrierSeen++
			}
			if msg.ID == derivedID {
				derivedSeen++
			}
		}
		if carrierSeen != 1 || derivedSeen != 0 {
			t.Fatalf("ForceCompact input carrierSeen=%d derivedSeen=%d, want 1 and 0: %+v", carrierSeen, derivedSeen, rec.seen)
		}
	})

	t.Run("orphaned derived note is retained", func(t *testing.T) {
		mgr, data := newCompactionManager(t, cfg)
		rec := &recordingCompactor{ContextCompactor: mgr.Compactor}
		mgr.SetCompactor(rec)

		ctx := t.Context()
		sess, err := data.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create session", err)

		orphanID := api.MidTurnNoteID("carrier-compacted-away")
		testutil.FailErr(t, "append messages", data.Transcript.AppendMessages(ctx, sess.ID,
			api.Message{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "continue"},
			api.Message{ID: orphanID, Role: api.MessageRoleAssistant, Kind: api.MessageKindAgentNote, Content: "Earlier update whose carrier was compacted away."},
			api.Message{ID: "a2", Role: api.MessageRoleAssistant, Content: "Resuming from the earlier update."},
		))

		_, err = mgr.ForceCompact(ctx, sess.ID)
		testutil.FailErr(t, "ForceCompact", err)

		orphanSeen := 0
		for _, msg := range rec.seen {
			if msg.ID == orphanID {
				orphanSeen++
			}
		}
		if orphanSeen != 1 {
			t.Fatalf("ForceCompact input orphanSeen=%d, want 1: %+v", orphanSeen, rec.seen)
		}
	})
}

func TestBackgroundCompactionProjectionHandlesPresentCarrierAndOrphanNotes(t *testing.T) {
	bulky := strings.Repeat("diagnostic build output line\n", 180)
	cfg := compaction.DefaultCompactionConfig()
	cfg.BudgetTriggerPct = 10
	cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 2000, HardCeilingPct: 90, TargetPct: 12})
	cfg.KeepRecentMessages = 2

	t.Run("present carrier is not duplicated in compaction view or continuation", func(t *testing.T) {
		mgr, data := newCompactionManager(t, cfg)
		sc, ok := mgr.Compactor.(*compaction.SimpleCompactor)
		if !ok {
			t.Fatalf("expected *SimpleCompactor, got %T", mgr.Compactor)
		}

		ctx := t.Context()
		sess, err := data.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create session", err)

		carrierID := "bg-carrier"
		derivedID := api.MidTurnNoteID(carrierID)
		noteText := strings.Repeat("Publishing progress update for worker batch. ", 8)
		rows := []api.Message{
			{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "run the build"},
			{ID: carrierID, Role: api.MessageRoleAssistant, Content: noteText, ToolCalls: []api.ToolCall{{ID: "tc1", Name: "command"}}},
			{ID: derivedID, Role: api.MessageRoleAssistant, Kind: api.MessageKindAgentNote, Content: noteText},
			{ID: "tr1", Role: api.MessageRoleTool, Content: bulky, ToolResult: &api.ToolResult{Tool: "command", ToolCallID: "tc1"}},
			{ID: "u2", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "check next step"},
			{ID: "a2", Role: api.MessageRoleAssistant, Content: "Checking next step now."},
		}
		testutil.FailErr(t, "append messages", data.Transcript.AppendMessages(ctx, sess.ID, rows...))

		_, wrote, _ := mgr.runBackgroundCompactionPage(ctx, sess.ID, sc)
		if !wrote {
			t.Fatal("expected background compaction to publish a compaction view")
		}

		view, ok, err := data.Compaction.GetCompactionView(ctx, sess.ID)
		testutil.FailErr(t, "get compaction view", err)
		if !ok {
			t.Fatal("expected published compaction view")
		}

		singleCopyTokens := compaction.EstimateMessagesTokens(compaction.ContextMessagesFromAPI([]api.Message{rows[0], rows[1], rows[3], rows[4], rows[5]}))
		if view.TokensBefore != singleCopyTokens {
			t.Fatalf("view.TokensBefore = %d, want single-copy %d", view.TokensBefore, singleCopyTokens)
		}
		for _, msg := range view.Messages {
			if msg.ID == derivedID {
				t.Fatalf("carrier-matched derived note %s duplicated in published view.Messages: %+v", derivedID, view.Messages)
			}
		}
		if view.Continuation != nil {
			for _, src := range view.Continuation.Sources {
				if src.MessageID == derivedID {
					t.Fatalf("carrier-matched derived note %s duplicated in published continuation sources: %+v", derivedID, view.Continuation.Sources)
				}
			}
		}
	})

	t.Run("orphaned derived note is preserved in compaction projection", func(t *testing.T) {
		mgr, data := newCompactionManager(t, cfg)
		sc, ok := mgr.Compactor.(*compaction.SimpleCompactor)
		if !ok {
			t.Fatalf("expected *SimpleCompactor, got %T", mgr.Compactor)
		}

		ctx := t.Context()
		sess, err := data.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create session", err)

		orphanID := api.MidTurnNoteID("bg-compacted-carrier")
		rows := []api.Message{
			{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "continue"},
			{ID: "a0", Role: api.MessageRoleAssistant, Content: "Running checks.", ToolCalls: []api.ToolCall{{ID: "tc0", Name: "command"}}},
			{ID: "tr0", Role: api.MessageRoleTool, Content: bulky, ToolResult: &api.ToolResult{Tool: "command", ToolCallID: "tc0"}},
			{ID: orphanID, Role: api.MessageRoleAssistant, Kind: api.MessageKindAgentNote, Content: "Earlier update whose carrier was compacted away."},
			{ID: "a2", Role: api.MessageRoleAssistant, Content: "Continuing after earlier update."},
		}
		testutil.FailErr(t, "append messages", data.Transcript.AppendMessages(ctx, sess.ID, rows...))

		_, wrote, _ := mgr.runBackgroundCompactionPage(ctx, sess.ID, sc)
		if !wrote {
			t.Fatal("expected background compaction to publish a compaction view")
		}

		view, ok, err := data.Compaction.GetCompactionView(ctx, sess.ID)
		testutil.FailErr(t, "get compaction view", err)
		if !ok {
			t.Fatal("expected published compaction view")
		}

		keptInMessages := false
		for _, msg := range view.Messages {
			if msg.ID == orphanID {
				keptInMessages = true
			}
		}
		keptInSources := false
		if view.Continuation != nil {
			for _, src := range view.Continuation.Sources {
				if src.MessageID == orphanID {
					keptInSources = true
				}
			}
		}
		if !keptInMessages && !keptInSources {
			t.Fatalf("orphaned derived note %s dropped from compaction view: messages=%+v continuation=%+v", orphanID, view.Messages, view.Continuation)
		}
	})
}

func TestOmittedOrdinalsTreatsRetainedDerivedNoteAsPresent(t *testing.T) {
	t.Parallel()
	rows := []api.Message{
		{ID: "u1", Ord: 1, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "go"},
		{ID: "c1", Ord: 2, Role: api.MessageRoleAssistant, Content: "Working on it.", ToolCalls: []api.ToolCall{{ID: "tc1", Name: "task"}}},
		{ID: api.MidTurnNoteID("c1"), Ord: 3, Role: api.MessageRoleAssistant, Kind: api.MessageKindAgentNote, Content: "Working on it."},
		{ID: "r1", Ord: 4, Role: api.MessageRoleTool, Content: "ok", ToolResult: &api.ToolResult{Tool: "task", ToolCallID: "tc1"}},
	}
	from, through := omittedOrdinals(rows, compaction.ContextMessagesFromAPI(rows))
	if from != 0 || through != 0 {
		t.Fatalf("omittedOrdinals reported spurious omission (%d..%d) when all rows were retained", from, through)
	}
}

type recordingRequestBudgets struct {
	seen [][]api.Message
}

func (r *recordingRequestBudgets) RequestBudget(_ context.Context, _ string, req modelcall.CompletionRequest) modelcall.RequestBudget {
	r.seen = append(r.seen, append([]api.Message(nil), req.Messages...))
	return modelcall.RequestBudget{
		Window:   16000,
		Input:    modelcall.EstimateRequestInput(req),
		Output:   1024,
		Headroom: 512,
		Exact:    true,
	}
}

func TestFitRequestDropsCarrierMatchedNoteFromStoredViewKeepsOrphan(t *testing.T) {
	cfg := compaction.DefaultCompactionConfig()
	cfg = limitstest.Budget(t, cfg, limitstest.Window{Tokens: 16000, HardCeilingPct: 75, TargetPct: 50})
	mgr, data := newCompactionManager(t, cfg)

	ctx := t.Context()
	sess, err := data.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	carrierID := "view-carrier"
	derivedID := api.MidTurnNoteID(carrierID)
	orphanID := api.MidTurnNoteID("compacted-carrier")
	rows := []api.Message{
		{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "build it"},
		{ID: orphanID, Role: api.MessageRoleAssistant, Kind: api.MessageKindAgentNote, Content: "Earlier update whose carrier was compacted away."},
		{ID: carrierID, Role: api.MessageRoleAssistant, Content: "Running tests now.", ToolCalls: []api.ToolCall{{ID: "tc1", Name: "command"}}},
		{ID: derivedID, Role: api.MessageRoleAssistant, Kind: api.MessageKindAgentNote, Content: "Running tests now."},
		{ID: "tr1", Role: api.MessageRoleTool, Content: "ok", ToolResult: &api.ToolResult{Tool: "command", ToolCallID: "tc1"}},
	}
	testutil.FailErr(t, "append messages", data.Transcript.AppendMessages(ctx, sess.ID, rows...))
	stored, err := data.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "get stored messages", err)

	// Publish a compaction view whose Messages include both the carrier-matched
	// derived note (which ApplyView retains for loop readers) and the orphan note.
	last := stored[len(stored)-1]
	testutil.FailErr(t, "put compaction view", data.Compaction.PutCompactionView(ctx, sess.ID, store.CompactionView{
		Generation:        1,
		Messages:          stored,
		CoveredThroughOrd: last.Ord,
		CoveredThroughID:  last.ID,
		SourceSeq:         last.Seq,
	}))
	sess, err = data.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "reload session", err)

	// Simulate post-assembly provider request messages (derived note already dropped by assembly).
	assembledHistory := api.DropDerivedMidTurnNotes(api.FilterPromptHistory(stored))
	req := modelcall.CompletionRequest{
		Messages: append([]api.Message{{Role: api.MessageRoleSystem, Content: "system preamble"}}, assembledHistory...),
	}
	budgets := &recordingRequestBudgets{}
	fitted, err := mgr.FitRequest(ctx, sess, assembledHistory, req, budgets, nil)
	testutil.FailErr(t, "FitRequest", err)

	if len(budgets.seen) == 0 {
		t.Fatal("expected RequestBudget to be invoked")
	}
	for i, candidate := range budgets.seen {
		carrierSeen, derivedSeen, orphanSeen := 0, 0, 0
		for _, msg := range candidate {
			switch msg.ID {
			case carrierID:
				carrierSeen++
			case derivedID:
				derivedSeen++
			case orphanID:
				orphanSeen++
			}
		}
		if carrierSeen != 1 || derivedSeen != 0 || orphanSeen != 1 {
			t.Fatalf("RequestBudget[%d] carrier=%d derived=%d orphan=%d, want 1/0/1: %+v",
				i, carrierSeen, derivedSeen, orphanSeen, candidate)
		}
	}

	carrierSeen, derivedSeen, orphanSeen := 0, 0, 0
	for _, msg := range fitted.Messages {
		switch msg.ID {
		case carrierID:
			carrierSeen++
		case derivedID:
			derivedSeen++
		case orphanID:
			orphanSeen++
		}
	}
	if carrierSeen != 1 || derivedSeen != 0 || orphanSeen != 1 {
		t.Fatalf("fitted.Messages carrier=%d derived=%d orphan=%d, want 1/0/1: %+v",
			carrierSeen, derivedSeen, orphanSeen, fitted.Messages)
	}
}
