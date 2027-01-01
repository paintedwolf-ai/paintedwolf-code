package loading

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workflowfacts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestDispatchRecordsWithdrawalsAndRouteChanges(t *testing.T) {
	ctx := context.Background()
	ledger := turnload.NewLedger()
	repo := &decisionReceiptStore{}
	svc := &Service{Ledger: ledger, sessionStore: repo, turnStore: repo, compactionStore: repo}
	sess := &api.Session{ID: "sess-standing-1"}

	contractFor := func(name string) toolcontract.Contract {
		if c, ok := toolcontract.Lookup(name); ok {
			return c
		}
		return toolcontract.External("mcp:" + name)
	}
	reg := tools.NewDefaultRegistry()
	for _, def := range []tools.Definition{
		{
			Meta:     tools.ToolMeta{Name: "edit", Deferred: true, Description: "Edit file", ArgsSchema: map[string]any{"type": "object"}},
			Contract: contractFor("edit"),
			Handler:  func(context.Context, map[string]any, tools.ToolContext) (string, error) { return "ok", nil },
		},
		{
			Meta:     tools.ToolMeta{Name: "git_diff", Deferred: true, Description: "Git diff", ArgsSchema: map[string]any{"type": "object"}},
			Contract: contractFor("git_diff"),
			Handler:  func(context.Context, map[string]any, tools.ToolContext) (string, error) { return "ok", nil },
		},
		{
			Meta:     tools.ToolMeta{Name: "web_search", Deferred: true, Description: "Web search", ArgsSchema: map[string]any{"type": "object"}},
			Contract: contractFor("web_search"),
			Handler:  func(context.Context, map[string]any, tools.ToolContext) (string, error) { return "ok", nil },
		},
		{
			Meta:     tools.ToolMeta{Name: "mcp_alpha", Deferred: true, Source: tools.ToolSourceMCP, SourceID: "alpha", Description: "Alpha", ArgsSchema: map[string]any{"type": "object"}},
			Contract: contractFor("mcp_alpha"),
			Handler:  func(context.Context, map[string]any, tools.ToolContext) (string, error) { return "ok", nil },
		},
	} {
		testutil.FailErr(t, "register "+def.Meta.Name, reg.RegisterDefinition(def))
	}

	// A chat no user message opened has no turn to record a route change under.
	svc.RecordModelFailover(ctx, &api.Session{ID: "sess-unopened"}, "provider", "first", "backup", "second")
	alpha, _ := reg.Definition("mcp_alpha")
	opening := turnload.TurnOpening{
		OpeningMessageID: "opening",
		Loadable:         []string{"edit", "git_diff", "web_search", "mcp_alpha", "mcp_gone"},
		Identities:       map[string]string{"mcp_alpha": "mcp:alpha", "mcp_gone": "mcp:gone"},
	}
	ledger.BeginTurn(sess.ID, opening, turnload.Decision{Tools: map[string]float64{"edit": .9, "mcp_gone": .9}})
	ledger.Activate(sess.ID, []string{"mcp_alpha", "git_diff"}, "inspect")
	permitted := []tools.ToolMeta{{Name: "git_diff"}, {Name: "web_search"}, alpha.Meta}
	for range 2 {
		svc.ReconcileStandingTools(ctx, sess, permitted, toolsurface.Compile(nil, []string{"git_diff", "web_search", "mcp_alpha"}), reg)
	}
	ledger.Activate(sess.ID, []string{"edit", "mcp_gone"}, "retry")
	if active := svc.LoadedTools(sess.ID); len(active) != 2 || !active["git_diff"] || !active["mcp_alpha"] {
		t.Fatalf("unexpected standing grants after withdrawals: %v", active)
	}
	svc.RecordModelFailover(ctx, sess, "provider", "first", "backup", "second")
	reasons := []string{string(turnload.WithdrawalUnavailability), string(turnload.WithdrawalPolicyRevocation), string(turnload.ColdModelChanged)}
	if len(repo.receipts) != len(reasons) {
		t.Fatalf("receipts: %+v", repo.receipts)
	}
	for i, r := range repo.receipts {
		if r.Trigger != store.TurnLoadTriggerVisibility || r.OpeningMessageID != opening.OpeningMessageID || r.Reason != reasons[i] {
			t.Fatalf("incorrect visibility receipt: %+v", r)
		}
	}
	route := repo.receipts[2]
	var change map[string]string
	testutil.FailErr(t, "route", json.Unmarshal([]byte(route.Decisions), &change))
	if change["from_provider"] != "provider" || change["from_model"] != "first" || change["to_provider"] != "backup" || change["to_model"] != "second" {
		t.Fatalf("route: %v", change)
	}
	var standing turnload.Standing
	testutil.FailErr(t, "standing", json.Unmarshal([]byte(route.Standing), &standing))
	restarted := turnload.NewLedger()
	restarted.Restore(sess.ID, standing, nil)
	restarted.ReconcileCatalog(sess.ID, opening.OpeningMessageID, opening.Surface(), "")
	if active := restarted.Active(sess.ID); len(active) != 2 || !active["git_diff"] || !active["mcp_alpha"] {
		t.Fatalf("restart lost or resurrected grants: %v", active)
	}
}

// A route change belongs to the visible turn it happens in, whether a person's
// prompt or a standing watch run's prompt opened it, and records no decision.
func TestRouteChangesRecordUnderTheirVisibleTurn(t *testing.T) {
	ctx := t.Context()
	repo := &decisionReceiptStore{}
	svc := &Service{Ledger: turnload.NewLedger(), sessionStore: repo, turnStore: repo, compactionStore: repo}
	sess := &api.Session{ID: "sess-route"}
	failover := func(opening string) {
		t.Helper()
		before := len(repo.receipts)
		svc.RecordModelFailover(ctx, sess, "provider", "first", "backup", "second")
		if len(repo.receipts) != before+1 {
			t.Fatalf("route change toward %q was not recorded", opening)
		}
		last := repo.receipts[before]
		if last.Reason != string(turnload.ColdModelChanged) || last.OpeningMessageID != opening {
			t.Fatalf("route change recorded under %q, want %q: %+v", last.OpeningMessageID, opening, last)
		}
	}
	firstTurn := func() bool {
		return svc.Boundary(ctx, sess, svc.DecidedBefore(ctx, sess.ID)).Reason == turnload.ColdFirstTurn
	}

	watchPrompt := api.Message{
		ID: "watch-run", Role: api.MessageRoleUser, Origin: api.MessageOriginHost, Kind: api.MessageKindStandingWatchPrompt,
		Visibility: api.MessageVisibilityTranscript, Content: "Check the release notes",
	}
	watchRun := promptinput.Input{SubmissionID: watchPrompt.ID, Text: watchPrompt.Content, HostSignal: &promptinput.HostSignal{
		Kind: api.MessageKindStandingWatchPrompt, ID: "standing_watch_run:" + watchPrompt.ID, TranscriptVisible: true,
	}}
	history := []api.Message{watchPrompt}
	mustBegin(t, svc, sess, watchRun, history, history, watchPrompt.ID)
	failover(watchPrompt.ID)
	mustBegin(t, svc, sess, promptinput.Input{}, history, history, "")
	failover(watchPrompt.ID)
	if !firstTurn() {
		t.Fatal("a watch run's route changes made the chat's next decided turn warm")
	}

	person := api.Message{ID: "person", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Summarize what changed"}
	history = append(history, person)
	repo.receipts = append(repo.receipts, store.TurnLoadReceipt{SessionID: sess.ID, OpeningMessageID: person.ID, Trigger: store.TurnLoadTriggerTurn})
	mustBegin(t, svc, sess, promptinput.Input{SubmissionID: person.ID, Text: person.Content}, history, history, person.ID)
	failover(person.ID)
	mustBegin(t, svc, sess, promptinput.Input{}, history, history, "")
	failover(person.ID)
	if firstTurn() {
		t.Fatal("a decided turn left the chat's next turn first")
	}

	// The new watch may follow an instruction whose ranking never finished.
	person.ID = "unranked"
	watchPrompt.ID = "next-watch"
	watchPrompt.WorkflowRunID = "active"
	watchRun.SubmissionID = watchPrompt.ID
	watchRun.HostSignal.ID = "standing_watch_run:" + watchPrompt.ID
	history = append(history, person, watchPrompt)
	wake := promptinput.Input{HostSignal: &promptinput.HostSignal{Kind: api.MessageKindHostLoopWake}}
	recoverTurn := promptinput.Input{Recovery: &api.PromptRecovery{Action: "retry"}}
	if got := mustBegin(t, svc, sess, watchRun, nil, nil, watchPrompt.ID); got != nil {
		t.Fatal("a visible host signal caused a ranking")
	}
	failover(watchPrompt.ID)
	if !svc.HasRequest(ctx, sess, history) {
		t.Fatal("watch continuation lost its supplied request")
	}
	for _, in := range []promptinput.Input{wake, recoverTurn} {
		// Fitting can remove the watch and leave the previous instruction.
		svc.Ledger = turnload.NewLedger()
		if got := mustBegin(t, svc, sess, in, history, history[:len(history)-1], ""); got != nil {
			t.Fatal("continuing the watch ranked a previous instruction")
		}
		failover(watchPrompt.ID)
	}
	svc.workflows = resolvedWorkflow(workflowfacts.ResolvedWorkflowRequest{RunID: "active"})
	foreign := person
	foreign.WorkflowRunID = "other"
	for _, in := range []promptinput.Input{wake, recoverTurn} {
		mustBegin(t, svc, sess, in, append(history, foreign), nil, "")
		failover(watchPrompt.ID)
	}

	noReceipt := func(in promptinput.Input, rows []api.Message) {
		t.Helper()
		before := len(repo.receipts)
		mustBegin(t, svc, sess, in, rows, nil, "")
		svc.RecordModelFailover(ctx, sess, "provider", "first", "backup", "second")
		if len(repo.receipts) != before || svc.Ledger.TurnMessageID(sess.ID) != "" {
			t.Fatal("a run with no matching opening borrowed another turn")
		}
	}
	noReceipt(wake, nil)
	noReceipt(recoverTurn, []api.Message{foreign})
	svc.workflows = unreadableWorkflow{}
	noReceipt(wake, history)
	sess.ParentSessionID = "parent"
	priorJob := []api.Message{{
		ID: "other", Role: api.MessageRoleUser, Origin: api.MessageOriginUser,
		Kind: api.MessageKindWorkerAssignment, WorkerID: "previous", Content: "review",
	}}
	noReceipt(promptinput.Input{WorkerJobID: "current"}, priorJob)
	noReceipt(recoverTurn, priorJob)
	noReceipt(wake, priorJob)
}

func mustBegin(t *testing.T, svc *Service, sess *api.Session, in promptinput.Input, source, history []api.Message, openingMessageID string) *Decision {
	t.Helper()
	decision, err := svc.Begin(t.Context(), sess, in, source, history, "", "coordinator", openingMessageID)
	testutil.FailErr(t, "begin turn loading", err)
	return decision
}
