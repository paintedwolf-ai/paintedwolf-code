package workerresults

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/citationmd"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/closeouts"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type memoryTranscript struct{ messages *store.Repositories }

func (m memoryTranscript) Append(ctx context.Context, session string, messages ...api.Message) error {
	return m.messages.Transcript.AppendMessages(ctx, session, messages...)
}

func newCardTestStore(t *testing.T) (*store.Repositories, func(parentID, jobID string)) {
	t.Helper()
	database := testdbfixture.Open(t, "sessions.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	seedJob := func(parentID, jobID string) {
		t.Helper()
		_, err := database.ExecContext(t.Context(),
			`INSERT OR IGNORE INTO worker_jobs (id, project_id, parent_session_id, agent_type, prompt, brief, created_at) VALUES (?, ?, ?, 'implementer', 'fixture', 'fixture', '2026-12-20T00:00:00Z')`,
			jobID, testdbseed.DefaultProjectID, parentID)
		testutil.FailErr(t, "seed worker job "+jobID, err)
	}
	return store.NewSQL(database), seedJob
}

func TestCardsRetainDispatchIdentityAcrossCompletionRetries(t *testing.T) {
	messages, seedJob := newCardTestStore(t)
	parent, err := messages.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)
	seedJob(parent.ID, "job")
	cards := NewCards(messages.Transcript, memoryTranscript{messages}, nil, nil)
	input := WorkerDispatchRowInput{JobID: "job", AgentType: "implementer", ChildSessionID: "child", ToolCallID: "call"}
	testutil.FailErr(t, "record dispatch", cards.Ensure(t.Context(), parent.ID, input))
	before, err := messages.Transcript.GetMessages(t.Context(), parent.ID)
	testutil.FailErr(t, "read dispatch", err)
	envelope := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{JobID: "job", ChildSessionID: "child", AgentType: "implementer", State: "complete", Summary: "Updated the report"})
	summary := &api.WorkerSummaryMeta{WorkerID: "job", ChildSessionID: "child", AgentType: "implementer", Status: api.WorkerSummaryStatusComplete, Envelope: envelope}
	for range 2 {
		testutil.FailErr(t, "project completion", cards.Project(t.Context(), parent.ID, "job", summary))
	}
	after, err := messages.Transcript.GetMessages(t.Context(), parent.ID)
	testutil.FailErr(t, "read completion", err)
	if len(before) != 2 || len(after) != 3 {
		t.Fatalf("expected immutable dispatch pair + one append-only completion row: before=%d after=%d", len(before), len(after))
	}
	if before[1].ID != after[1].ID || after[1].ToolResult.ToolCallID != "call" ||
		after[1].Content != before[1].Content || after[1].ToolResult.Content != before[1].ToolResult.Content ||
		after[1].WorkerSummary != nil {
		t.Fatalf("persisted dispatch row mutated: before=%+v after=%+v", before[1], after[1])
	}
	completion := after[2]
	wantID := WorkerCompletionMessageID(parent.ID, "job", "")
	if completion.ID != wantID || completion.WorkerID != "job" ||
		completion.Role != api.MessageRoleUser || completion.ToolResult != nil ||
		completion.Visibility != api.MessageVisibilityInternal || completion.WorkerSummary == nil ||
		completion.Content != envelope || completion.Authority != api.ContentAuthorityNone ||
		!api.IsWorkerCompletionRecordMessage(completion) || !api.IsPromptHistoryMessage(completion) {
		t.Fatalf("append-only completion row malformed: %+v", completion)
	}
}

func TestCardsProjectDeduplicatesConcurrentReplayAtomically(t *testing.T) {
	messages, seedJob := newCardTestStore(t)
	parent, err := messages.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)
	seedJob(parent.ID, "job-concurrent")
	cards := NewCards(messages.Transcript, memoryTranscript{messages}, nil, nil)
	input := WorkerDispatchRowInput{JobID: "job-concurrent", AgentType: "implementer", ChildSessionID: "child-concurrent", ToolCallID: "call-concurrent"}
	testutil.FailErr(t, "record dispatch", cards.Ensure(t.Context(), parent.ID, input))
	before, err := messages.Transcript.GetMessages(t.Context(), parent.ID)
	testutil.FailErr(t, "read dispatch", err)
	envelope := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
		JobID: "job-concurrent", ChildSessionID: "child-concurrent", AgentType: "implementer", State: "complete", Summary: "Done once",
	})
	const replays = 8
	errs := make(chan error, replays)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range replays {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			summary := &api.WorkerSummaryMeta{
				WorkerID:       "job-concurrent",
				ChildSessionID: "child-concurrent",
				AgentType:      "implementer",
				ResultHandle:   "r-concurrent-1",
				Round:          1,
				Status:         api.WorkerSummaryStatusComplete,
				Envelope:       envelope,
			}
			errs <- cards.Project(t.Context(), parent.ID, "job-concurrent", summary)
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		testutil.FailErr(t, "concurrent project", err)
	}
	after, err := messages.Transcript.GetMessages(t.Context(), parent.ID)
	testutil.FailErr(t, "read after concurrent replay", err)
	if len(after) != 3 {
		t.Fatalf("expected exactly 1 completion row after %d concurrent replays, got total %d messages: %+v", replays, len(after), after)
	}
	if after[1].Content != before[1].Content || after[1].WorkerSummary != nil {
		t.Fatalf("persisted dispatch row mutated during concurrent replay: %+v", after[1])
	}
	wantID := WorkerCompletionMessageID(parent.ID, "job-concurrent", "")
	if after[2].ID != wantID {
		t.Fatalf("completion ID = %q, want deterministic %q", after[2].ID, wantID)
	}
}

func TestCardsProjectReplayIdentityInvariantAcrossQueueAvailability(t *testing.T) {
	messages, seedJob := newCardTestStore(t)
	parent, err := messages.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)
	seedJob(parent.ID, "job-restart")
	queue := fakeTaskLookup{
		"job-restart": {
			ID:             "job-restart",
			ChildSessionID: "child-restart",
			AgentType:      "implementer",
			SourceCall:     api.WorkerSourceCall{ID: "call-restart"},
			WorkerName:     "fixer",
			ResultHandle:   "r-restart-1",
			Round:          2,
		},
	}
	cardsWithQueue := NewCards(messages.Transcript, memoryTranscript{messages}, queue, nil)
	testutil.FailErr(t, "ensure dispatch", cardsWithQueue.Ensure(t.Context(), parent.ID, WorkerDispatchRowInput{
		JobID:          "job-restart",
		AgentType:      "implementer",
		ChildSessionID: "child-restart",
		ToolCallID:     "call-restart",
	}))
	envelope := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
		JobID: "job-restart", ChildSessionID: "child-restart", AgentType: "implementer", State: "complete", Summary: "Done across restart",
	})
	// Before restart: queue populates ResultHandle and Round.
	testutil.FailErr(t, "project with queue", cardsWithQueue.Project(t.Context(), parent.ID, "job-restart", &api.WorkerSummaryMeta{
		WorkerID:       "job-restart",
		ChildSessionID: "child-restart",
		AgentType:      "implementer",
		Status:         api.WorkerSummaryStatusComplete,
		Envelope:       envelope,
	}))
	// After restart: queue is nil/pruned so ResultHandle and Round are absent.
	cardsWithoutQueue := NewCards(messages.Transcript, memoryTranscript{messages}, nil, nil)
	testutil.FailErr(t, "project without queue", cardsWithoutQueue.Project(t.Context(), parent.ID, "job-restart", &api.WorkerSummaryMeta{
		WorkerID:       "job-restart",
		ChildSessionID: "child-restart",
		AgentType:      "implementer",
		Status:         api.WorkerSummaryStatusComplete,
		Envelope:       envelope,
	}))
	after, err := messages.Transcript.GetMessages(t.Context(), parent.ID)
	testutil.FailErr(t, "read after restart replay", err)
	if len(after) != 3 {
		t.Fatalf("expected exactly 1 completion row across queue-availability change, got %d messages: %+v", len(after), after)
	}
	wantID := WorkerCompletionMessageID(parent.ID, "job-restart", "")
	if after[2].ID != wantID {
		t.Fatalf("completion ID = %q, want %q", after[2].ID, wantID)
	}
}

func TestCardsProjectDoesNotCollapseIdenticalPayloadDistinctOccurrences(t *testing.T) {
	messages, seedJob := newCardTestStore(t)
	parent, err := messages.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)
	seedJob(parent.ID, "job-decisions")
	cards := NewCards(messages.Transcript, memoryTranscript{messages}, nil, nil)
	testutil.FailErr(t, "ensure dispatch", cards.Ensure(t.Context(), parent.ID, WorkerDispatchRowInput{
		JobID:          "job-decisions",
		AgentType:      "implementer",
		ChildSessionID: "child-decisions",
		ToolCallID:     "call-decisions",
	}))
	// Identical question/envelope on two distinct worker attempts must NOT collapse,
	// while replaying either attempt deduplicates atomically.
	sameEnv := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
		JobID: "job-decisions", ChildSessionID: "child-decisions", AgentType: "implementer",
		State: string(api.WorkerSummaryStatusNeedsDecision), Summary: "Confirm target schema",
	})
	ws := &api.WorkerSummaryMeta{
		WorkerID: "job-decisions", ChildSessionID: "child-decisions", AgentType: "implementer",
		Status: api.WorkerSummaryStatusNeedsDecision, Envelope: sameEnv,
	}
	testutil.FailErr(t, "decision attempt 1", cards.ProjectOccurrence(t.Context(), parent.ID, "job-decisions", "decision:attempt:1", ws))
	testutil.FailErr(t, "decision attempt 1 replay", cards.ProjectOccurrence(t.Context(), parent.ID, "job-decisions", "decision:attempt:1", ws))
	testutil.FailErr(t, "decision attempt 2", cards.ProjectOccurrence(t.Context(), parent.ID, "job-decisions", "decision:attempt:2", ws))
	testutil.FailErr(t, "decision attempt 2 replay", cards.ProjectOccurrence(t.Context(), parent.ID, "job-decisions", "decision:attempt:2", ws))
	after, err := messages.Transcript.GetMessages(t.Context(), parent.ID)
	testutil.FailErr(t, "read transcript", err)
	if len(after) != 4 {
		t.Fatalf("expected dispatch pair + 2 distinct decision occurrences with identical payloads, got %d: %+v", len(after), after)
	}
	if after[2].ID != WorkerCompletionMessageID(parent.ID, "job-decisions", "decision:attempt:1") ||
		after[3].ID != WorkerCompletionMessageID(parent.ID, "job-decisions", "decision:attempt:2") ||
		after[2].ID == after[3].ID {
		t.Fatalf("distinct decision occurrences collapsed: row2=%q row3=%q", after[2].ID, after[3].ID)
	}
}

func TestCardsProjectTerminalIdentityInvariantAcrossMutableMergeAndDeliveryChanges(t *testing.T) {
	messages, seedJob := newCardTestStore(t)
	parent, err := messages.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)
	seedJob(parent.ID, "job-mutable-replay")
	seedJob(parent.ID, "job-holds")
	cards := NewCards(messages.Transcript, memoryTranscript{messages}, nil, nil)
	testutil.FailErr(t, "ensure dispatch", cards.Ensure(t.Context(), parent.ID, WorkerDispatchRowInput{
		JobID:          "job-mutable-replay",
		AgentType:      "implementer",
		ChildSessionID: "child-mutable-replay",
		ToolCallID:     "call-mutable-replay",
	}))
	envPending := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
		JobID: "job-mutable-replay", ChildSessionID: "child-mutable-replay", AgentType: "implementer",
		State: string(api.WorkerSummaryStatusComplete), MergeStatus: string(api.WorkerMergeStatusPending),
		Summary: "Implemented feature", Digest: "digest v1",
	})
	testutil.FailErr(t, "first publish", cards.Project(t.Context(), parent.ID, "job-mutable-replay", &api.WorkerSummaryMeta{
		WorkerID: "job-mutable-replay", ChildSessionID: "child-mutable-replay", AgentType: "implementer",
		Status: api.WorkerSummaryStatusComplete, Envelope: envPending,
	}))
	envLandedBlocked := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
		JobID: "job-mutable-replay", ChildSessionID: "child-mutable-replay", AgentType: "implementer",
		State: string(api.WorkerSummaryStatusFailed), MergeStatus: string(api.WorkerMergeStatusMerged),
		Summary: "Implemented feature", Digest: "digest v2 blocked",
	})
	testutil.FailErr(t, "replay publish", cards.Project(t.Context(), parent.ID, "job-mutable-replay", &api.WorkerSummaryMeta{
		WorkerID: "job-mutable-replay", ChildSessionID: "child-mutable-replay", AgentType: "implementer",
		Status: api.WorkerSummaryStatusFailed, Envelope: envLandedBlocked,
	}))
	after, err := messages.Transcript.GetMessages(t.Context(), parent.ID)
	testutil.FailErr(t, "read transcript", err)
	if len(after) != 3 {
		t.Fatalf("mutable merge/delivery replay duplicated terminal completion row: got %d messages: %+v", len(after), after)
	}

	// Sequential holds across two workflow pause revisions with IDENTICAL proof must
	// NOT collapse, while replaying each pause revision deduplicates atomically.
	testutil.FailErr(t, "ensure hold job", cards.Ensure(t.Context(), parent.ID, WorkerDispatchRowInput{
		JobID: "job-holds", AgentType: "implementer", ChildSessionID: "child-holds", ToolCallID: "call-holds",
	}))
	sameReport := api.WorkerChangeReport{ReceiptCount: 1, ChangedPaths: []string{"a.go"}}
	testutil.FailErr(t, "hold rev 3", cards.Hold(t.Context(), parent.ID, HoldInput{
		JobID: "job-holds", AgentType: "implementer", ChildSessionID: "child-holds",
		OccurrenceID: "hold:run:r1:rev:3", Report: sameReport,
	}))
	testutil.FailErr(t, "hold rev 3 replay", cards.Hold(t.Context(), parent.ID, HoldInput{
		JobID: "job-holds", AgentType: "implementer", ChildSessionID: "child-holds",
		OccurrenceID: "hold:run:r1:rev:3", Report: sameReport,
	}))
	testutil.FailErr(t, "hold rev 5 identical proof", cards.Hold(t.Context(), parent.ID, HoldInput{
		JobID: "job-holds", AgentType: "implementer", ChildSessionID: "child-holds",
		OccurrenceID: "hold:run:r1:rev:5", Report: sameReport,
	}))
	testutil.FailErr(t, "hold rev 5 replay", cards.Hold(t.Context(), parent.ID, HoldInput{
		JobID: "job-holds", AgentType: "implementer", ChildSessionID: "child-holds",
		OccurrenceID: "hold:run:r1:rev:5", Report: sameReport,
	}))
	afterHolds, err := messages.Transcript.GetMessages(t.Context(), parent.ID)
	testutil.FailErr(t, "read holds", err)
	// 3 rows from job-mutable-replay + 2 dispatch rows for job-holds + 2 distinct holds = 7 rows.
	if len(afterHolds) != 7 {
		t.Fatalf("expected 2 distinct holds with identical proof (replays deduped), got %d total messages: %+v", len(afterHolds), afterHolds)
	}

	// Nonterminal outcomes must fail closed at the writer boundary when occurrenceID is missing.
	if err := cards.Hold(t.Context(), parent.ID, HoldInput{
		JobID: "job-holds", AgentType: "implementer", ChildSessionID: "child-holds",
		OccurrenceID: "", Report: sameReport,
	}); err == nil {
		t.Fatal("expected error when Cards.Hold omits OccurrenceID")
	}
	missingDecEnv := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
		JobID: "job-holds", ChildSessionID: "child-holds", AgentType: "implementer",
		State: string(api.WorkerSummaryStatusNeedsDecision), Summary: "Need approval",
	})
	if err := cards.Project(t.Context(), parent.ID, "job-holds", &api.WorkerSummaryMeta{
		WorkerID: "job-holds", ChildSessionID: "child-holds", AgentType: "implementer",
		Status: api.WorkerSummaryStatusNeedsDecision, Envelope: missingDecEnv,
	}); err == nil {
		t.Fatal("expected error when Cards.Project projects needs_decision without occurrenceID")
	}
}

// A round an instruction started completes onto that instruction's result;
// an instruction that reached a running round started nothing to complete.
func TestInstructedRoundCompletesOntoItsInstruction(t *testing.T) {
	messages, seedJob := newCardTestStore(t)
	parent, err := messages.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)
	seedJob(parent.ID, "round-2")
	instruct := func(callID string, dispatch *api.WorkerDispatch) []api.Message {
		return []api.Message{
			{ID: callID + "-a", Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: callID, Name: "instruct_worker"}}},
			{ID: callID + "-t", Role: api.MessageRoleTool, Content: `{"worker":"fixer","outcome":"started"}`,
				ToolResult: &api.ToolResult{Tool: "instruct_worker", ToolCallID: callID, Dispatch: dispatch}},
		}
	}
	testutil.FailErr(t, "append", messages.Transcript.AppendMessages(t.Context(), parent.ID, append(
		instruct("queued", nil), instruct("started", &api.WorkerDispatch{WorkerID: "round-2", ChildSessionID: "child", AgentType: "implementer"})...)...))
	queue := fakeTaskLookup{"round-2": {ID: "round-2", ChildSessionID: "child", AgentType: "implementer", SourceCall: api.WorkerSourceCall{ID: "started"}}}
	cards := NewCards(messages.Transcript, memoryTranscript{messages}, queue, nil)
	envelope := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{JobID: "round-2", ChildSessionID: "child", AgentType: "implementer", State: "complete", Summary: "Added Count"})
	summary := &api.WorkerSummaryMeta{WorkerID: "round-2", ChildSessionID: "child", AgentType: "implementer", Status: api.WorkerSummaryStatusComplete, Envelope: envelope}
	unreadable := NewCards(messages.Transcript, memoryTranscript{messages}, fakeTaskLookup{"round-2": nil}, nil)
	if err := unreadable.Project(t.Context(), parent.ID, "round-2", summary); !errors.Is(err, errJobUnreadable) {
		t.Fatalf("card of an unreadable job = %v, want its read failure", err)
	}
	beforeRetry, err := messages.Transcript.GetMessages(t.Context(), parent.ID)
	testutil.FailErr(t, "read before retry", err)
	if len(beforeRetry) != 4 {
		t.Fatalf("failed task read mutated transcript before retry: got %d messages, want 4", len(beforeRetry))
	}
	testutil.FailErr(t, "project completion", cards.Project(t.Context(), parent.ID, "round-2", summary))
	after, err := messages.Transcript.GetMessages(t.Context(), parent.ID)
	testutil.FailErr(t, "read", err)
	if len(after) != 5 || after[3].Content != `{"worker":"fixer","outcome":"started"}` || after[3].WorkerSummary != nil || after[1].WorkerSummary != nil {
		t.Fatalf("dispatch rows mutated: %+v", after)
	}
	if after[4].Role != api.MessageRoleUser || after[4].ToolResult != nil || after[4].Content != envelope || after[4].WorkerSummary == nil || after[4].WorkerSummary.WorkerID != "round-2" {
		t.Fatalf("append-only completion did not preserve round-2 identity: %+v", after[4])
	}
}

var errJobUnreadable = errors.New("job unreadable")

// A job without a task cannot be read.
type fakeTaskLookup map[string]*api.WorkerTask

func (f fakeTaskLookup) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	task, ok := f[id]
	if ok && task == nil {
		return nil, false, errJobUnreadable
	}
	return task, ok, nil
}

func TestCardsRejectMismatchedEnvelopeBeforeChangingTranscript(t *testing.T) {
	messages, _ := newCardTestStore(t)
	parent, err := messages.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)
	cards := NewCards(messages.Transcript, memoryTranscript{messages}, nil, nil)
	envelope := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{JobID: "job", ChildSessionID: "child", AgentType: "reviewer", State: "complete"})
	summary := &api.WorkerSummaryMeta{WorkerID: "job", ChildSessionID: "child", AgentType: "implementer", Status: api.WorkerSummaryStatusComplete, Envelope: envelope}
	if err := cards.Project(t.Context(), parent.ID, "job", summary); err == nil {
		t.Fatal("mismatched completion identity admitted")
	}
	after, err := messages.Transcript.GetMessages(t.Context(), parent.ID)
	testutil.FailErr(t, "read unchanged transcript", err)
	if len(after) != 0 {
		t.Fatalf("invalid completion changed transcript: %+v", after)
	}
}

type checkedTerminalWriter struct {
	memoryTranscript
	before  func()
	failure error
}

func (w checkedTerminalWriter) Append(ctx context.Context, session string, msgs ...api.Message) error {
	for _, msg := range msgs {
		if msg.WorkerSummary != nil {
			w.before()
			if w.failure != nil {
				return w.failure
			}
		}
	}
	return w.memoryTranscript.Append(ctx, session, msgs...)
}

func TestTerminalWorkerPublicationRetiresPinnedCloseoutBeforeWake(t *testing.T) {
	for _, status := range []string{"complete", "failed", "canceled"} {
		for _, fails := range []bool{false, true} {
			t.Run(status+fmt.Sprint(fails), func(t *testing.T) {
				messages, seedJob := newCardTestStore(t)
				parent, err := messages.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
				testutil.FailErr(t, "create parent", err)
				seedJob(parent.ID, "job")
				other, err := messages.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
				testutil.FailErr(t, "create other", err)
				recovery := closeouts.New(messages.Sessions)
				for _, id := range []string{parent.ID, other.ID} {
					recovery.NoteCloseoutGroundingReject(t.Context(), id, policycode.InvestHandleNotObserved.String(), "old", guidance.ParseCloseoutDraft("stale body", citationmd.Options{}), nil)
				}
				before, err := recovery.RecordGroundingFriction(t.Context(), parent.ID)
				testutil.FailErr(t, "record friction before", err)
				writer := checkedTerminalWriter{memoryTranscript: memoryTranscript{messages}, before: func() {
					if state := recovery.CloseoutStallState(t.Context(), parent.ID); state.Active || state.Draft.Synthesis != "" || state.Attempt != 1 {
						t.Fatalf("publication retained old conclusion or reset budgets: %+v", state)
					}
				}}
				if fails {
					writer.failure = errors.New("publication failed")
				}
				cards := NewCards(messages.Transcript, writer, nil, recovery)
				target := parent
				if status == "failed" {
					target, err = messages.Sessions.CreateChild(t.Context(), parent, api.SpawnChildRequest{AgentType: "implementer"})
					testutil.FailErr(t, "nested parent", err)
				}
				envelope := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{JobID: "job", ChildSessionID: "child", AgentType: "implementer", State: status})
				summary := &api.WorkerSummaryMeta{WorkerID: "job", ChildSessionID: "child", AgentType: "implementer", Status: api.WorkerSummaryStatus(status), Envelope: envelope}
				err = cards.Project(t.Context(), target.ID, "job", summary)
				if (err != nil) != fails {
					t.Fatalf("publication err=%v want failure=%v", err, fails)
				}
				if got, err := recovery.RecordGroundingFriction(t.Context(), parent.ID); err != nil || got.Remaining != before.Remaining-1 {
					t.Fatalf("publication reset friction: before=%+v after=%+v", before, got)
				}
				if state := recovery.CloseoutStallState(t.Context(), other.ID); !state.Active || state.Draft.Synthesis != "stale body" {
					t.Fatalf("unrelated root changed: %+v", state)
				}
				// No parent wake or worker-result acknowledgement is needed for retirement.
			})
		}
	}
}

// H5: when a stored assistant message already owns SourceToolCallID with no
// tool row, Project must still land the completion envelope on that call.
func TestProjectAppendsMissingToolRowForOwningAssistantCall(t *testing.T) {
	messages, seedJob := newCardTestStore(t)
	parent, err := messages.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)
	seedJob(parent.ID, "job-orphan")
	assistantMsg := api.Message{
		ID:     "assistant-orphan",
		Role:   api.MessageRoleAssistant,
		Origin: api.MessageOriginModel,
		ToolCalls: []api.ToolCall{{
			ID:   "call-orphan",
			Name: "task",
			Args: map[string]any{
				"name":       "fixer",
				"agent_type": "implementer",
				"brief":      map[string]any{"goal": "Repair projection"},
			},
		}},
	}
	testutil.FailErr(t, "append assistant call without tool row", messages.Transcript.AppendMessages(t.Context(), parent.ID, assistantMsg))
	queue := fakeTaskLookup{
		"job-orphan": {
			ID:             "job-orphan",
			ChildSessionID: "child-orphan",
			AgentType:      "implementer",
			Brief:          "Repair projection",
			SourceCall:     api.WorkerSourceCall{ID: "call-orphan"},
			WorkerName:     "fixer",
		},
	}
	cards := NewCards(messages.Transcript, memoryTranscript{messages}, queue, nil)
	envelope := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
		JobID:          "job-orphan",
		ChildSessionID: "child-orphan",
		AgentType:      "implementer",
		State:          "complete",
		Summary:        "Repaired the missing projection",
	})
	summary := &api.WorkerSummaryMeta{
		WorkerID:       "job-orphan",
		ChildSessionID: "child-orphan",
		AgentType:      "implementer",
		Status:         api.WorkerSummaryStatusComplete,
		Envelope:       envelope,
	}
	testutil.FailErr(t, "project completion", cards.Project(t.Context(), parent.ID, "job-orphan", summary))
	after, err := messages.Transcript.GetMessages(t.Context(), parent.ID)
	testutil.FailErr(t, "read projected transcript", err)
	if len(after) != 3 {
		t.Fatalf("expected 3 messages (owning assistant + immutable dispatch tool row + append-only completion row), got %d: %+v", len(after), after)
	}
	if after[0].ID != assistantMsg.ID {
		t.Fatalf("owning assistant changed: got %q want %q", after[0].ID, assistantMsg.ID)
	}
	toolMsg := after[1]
	if toolMsg.Role != api.MessageRoleTool || toolMsg.ToolResult == nil {
		t.Fatalf("appended dispatch message is not a tool result: %+v", toolMsg)
	}
	if toolMsg.ToolResult.ToolCallID != "call-orphan" || toolMsg.ToolResult.AssistantMessageID != assistantMsg.ID {
		t.Fatalf("tool row not bound to owning call: call_id=%q assistant_id=%q", toolMsg.ToolResult.ToolCallID, toolMsg.ToolResult.AssistantMessageID)
	}
	if toolMsg.ToolResult.Tool != "task" || toolMsg.ToolResult.Dispatch == nil || toolMsg.ToolResult.Dispatch.WorkerID != "job-orphan" {
		t.Fatalf("tool row dispatch mismatch: %+v", toolMsg.ToolResult)
	}
	if toolMsg.WorkerSummary != nil || toolMsg.Content == envelope {
		t.Fatalf("persisted dispatch row must stay immutable: summary=%+v content=%q", toolMsg.WorkerSummary, toolMsg.Content)
	}
	completion := after[2]
	if completion.Role != api.MessageRoleUser || completion.ToolResult != nil || completion.WorkerSummary == nil || completion.Content != envelope {
		t.Fatalf("append-only completion row missing envelope: %+v", completion)
	}
}

func TestProjectMissingToolRowIsIdempotentAcrossRepeatedProjection(t *testing.T) {
	messages, seedJob := newCardTestStore(t)
	parent, err := messages.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)
	seedJob(parent.ID, "job-repeat")
	assistantMsg := api.Message{
		ID:     "assistant-repeat",
		Role:   api.MessageRoleAssistant,
		Origin: api.MessageOriginModel,
		ToolCalls: []api.ToolCall{{
			ID:   "call-repeat",
			Name: "task",
			Args: map[string]any{"name": "fixer", "agent_type": "implementer", "brief": map[string]any{"goal": "Retry safely"}},
		}},
	}
	testutil.FailErr(t, "append assistant call", messages.Transcript.AppendMessages(t.Context(), parent.ID, assistantMsg))
	queue := fakeTaskLookup{
		"job-repeat": {
			ID:             "job-repeat",
			ChildSessionID: "child-repeat",
			AgentType:      "implementer",
			Brief:          "Retry safely",
			SourceCall:     api.WorkerSourceCall{ID: "call-repeat"},
			WorkerName:     "fixer",
		},
	}
	cards := NewCards(messages.Transcript, memoryTranscript{messages}, queue, nil)
	envelope := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
		JobID:          "job-repeat",
		ChildSessionID: "child-repeat",
		AgentType:      "implementer",
		State:          "complete",
		Summary:        "Finished once",
	})
	summary := &api.WorkerSummaryMeta{
		WorkerID:       "job-repeat",
		ChildSessionID: "child-repeat",
		AgentType:      "implementer",
		Status:         api.WorkerSummaryStatusComplete,
		Envelope:       envelope,
	}
	testutil.FailErr(t, "first project", cards.Project(t.Context(), parent.ID, "job-repeat", summary))
	first, err := messages.Transcript.GetMessages(t.Context(), parent.ID)
	testutil.FailErr(t, "read after first project", err)
	testutil.FailErr(t, "second project", cards.Project(t.Context(), parent.ID, "job-repeat", summary))
	second, err := messages.Transcript.GetMessages(t.Context(), parent.ID)
	testutil.FailErr(t, "read after second project", err)
	if len(first) != 3 || len(second) != 3 || first[1].ID != second[1].ID || first[2].ID != second[2].ID {
		t.Fatalf("repeated projection appended duplicate rows: first=%d second=%d", len(first), len(second))
	}
}

func TestProjectMissingToolRowPreservesOwningCallIdentityAndArgs(t *testing.T) {
	messages, seedJob := newCardTestStore(t)
	parent, err := messages.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)
	seedJob(parent.ID, "job-instruct-2")
	owningArgs := map[string]any{
		"worker":       "fixer",
		"instructions": "Run the parser tests and fix failures",
	}
	assistantMsg := api.Message{
		ID:     "assistant-instruct",
		Role:   api.MessageRoleAssistant,
		Origin: api.MessageOriginModel,
		ToolCalls: []api.ToolCall{{
			ID:   "call-instruct-2",
			Name: "instruct_worker",
			Args: owningArgs,
		}},
	}
	testutil.FailErr(t, "append owning instruct_worker call", messages.Transcript.AppendMessages(t.Context(), parent.ID, assistantMsg))
	queue := fakeTaskLookup{
		"job-instruct-2": {
			ID:             "job-instruct-2",
			ChildSessionID: "child-instruct",
			AgentType:      "implementer",
			Brief:          "Fallback brief that should not overwrite owning args",
			SourceCall:     api.WorkerSourceCall{ID: "call-instruct-2"},
			WorkerName:     "fixer",
		},
	}
	cards := NewCards(messages.Transcript, memoryTranscript{messages}, queue, nil)
	envelope := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
		JobID:          "job-instruct-2",
		ChildSessionID: "child-instruct",
		AgentType:      "implementer",
		State:          "complete",
		Summary:        "Parser tests pass",
	})
	summary := &api.WorkerSummaryMeta{
		WorkerID:       "job-instruct-2",
		ChildSessionID: "child-instruct",
		AgentType:      "implementer",
		Status:         api.WorkerSummaryStatusComplete,
		Envelope:       envelope,
	}
	testutil.FailErr(t, "project completion", cards.Project(t.Context(), parent.ID, "job-instruct-2", summary))
	after, err := messages.Transcript.GetMessages(t.Context(), parent.ID)
	testutil.FailErr(t, "read projected transcript", err)
	if len(after) != 3 || after[1].ToolResult == nil || after[2].WorkerSummary == nil {
		t.Fatalf("unexpected transcript after projection: %+v", after)
	}
	tr := after[1].ToolResult
	if tr.AssistantMessageID != assistantMsg.ID || tr.Tool != "instruct_worker" || tr.ToolCallID != "call-instruct-2" {
		t.Fatalf("appended tool row lost owning call identity: assistant=%q tool=%q call=%q", tr.AssistantMessageID, tr.Tool, tr.ToolCallID)
	}
	if tr.ToolArgs["worker"] != "fixer" || tr.ToolArgs["instructions"] != "Run the parser tests and fix failures" {
		t.Fatalf("appended tool row did not preserve owning call args: %+v", tr.ToolArgs)
	}
}

func TestCardsAppendOnlyContractAcrossRealOutcomes(t *testing.T) {
	ctx := t.Context()
	messages, seedJob := newCardTestStore(t)
	parent, err := messages.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)
	const (
		jobID   = "job-append-only-real"
		childID = "child-append-only-real"
	)
	seedJob(parent.ID, jobID)

	enqueue := `{"job_id":"` + jobID + `","status":"enqueued"}`
	dispatch := api.Message{
		ID:      "dispatch-row",
		Role:    api.MessageRoleTool,
		Origin:  api.MessageOriginTool,
		Content: enqueue,
		ToolResult: &api.ToolResult{
			Tool:     "task",
			Content:  enqueue,
			Dispatch: &api.WorkerDispatch{WorkerID: jobID, AgentType: "implementer"},
		},
	}
	testutil.FailErr(t, "seed dispatch row", messages.Transcript.AppendMessages(ctx, parent.ID, dispatch))
	cards := NewCards(messages.Transcript, memoryTranscript{messages}, nil, nil)

	mkSummary := func(status api.WorkerSummaryStatus, text string) *api.WorkerSummaryMeta {
		env := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
			JobID:          jobID,
			ChildSessionID: childID,
			AgentType:      "implementer",
			State:          string(status),
			Summary:        text,
		})
		return &api.WorkerSummaryMeta{
			WorkerID:       jobID,
			ChildSessionID: childID,
			AgentType:      "implementer",
			Status:         status,
			Envelope:       env,
		}
	}

	// Unkeyed nonterminal outcome must be rejected without mutating the transcript.
	if err := cards.Project(ctx, parent.ID, jobID, mkSummary(api.WorkerSummaryStatusHeld, "waiting")); err == nil {
		t.Fatal("expected unkeyed nonterminal held summary to fail")
	}

	// Real lifecycle: held -> needs_decision -> complete -> duplicate terminal replay.
	testutil.FailErr(t, "project held", cards.ProjectOccurrence(ctx, parent.ID, jobID, "held:1", mkSummary(api.WorkerSummaryStatusHeld, "waiting on approval")))
	testutil.FailErr(t, "project needs_decision", cards.ProjectOccurrence(ctx, parent.ID, jobID, "decision:1", mkSummary(api.WorkerSummaryStatusNeedsDecision, "choose option")))
	testutil.FailErr(t, "project complete", cards.Project(ctx, parent.ID, jobID, mkSummary(api.WorkerSummaryStatusComplete, "finished work")))
	testutil.FailErr(t, "replay complete", cards.Project(ctx, parent.ID, jobID, mkSummary(api.WorkerSummaryStatusComplete, "finished work")))

	rows, err := messages.Transcript.GetMessages(ctx, parent.ID)
	testutil.FailErr(t, "read transcript", err)
	if len(rows) != 4 {
		t.Fatalf("got %d rows, want 1 immutable dispatch + 3 append-only outcome rows: %+v", len(rows), rows)
	}
	if rows[0].ID != "dispatch-row" || rows[0].Role != api.MessageRoleTool || rows[0].Content != enqueue || rows[0].WorkerSummary != nil {
		t.Fatalf("dispatch row mutated: %+v", rows[0])
	}
	wantStatuses := []api.WorkerSummaryStatus{
		api.WorkerSummaryStatusHeld,
		api.WorkerSummaryStatusNeedsDecision,
		api.WorkerSummaryStatusComplete,
	}
	for i, want := range wantStatuses {
		row := rows[i+1]
		if row.Role != api.MessageRoleUser || row.Origin != api.MessageOriginHost || row.Visibility != api.MessageVisibilityInternal ||
			row.WorkerID != jobID || row.WorkerSummary == nil || row.WorkerSummary.Status != want {
			t.Fatalf("outcome row %d = %+v want host user internal summary with status %s", i+1, row, want)
		}
	}
}

func TestOpenOutcomeFollowedByCompletionThroughPersistenceTranscriptAndNotices(t *testing.T) {
	if !api.WorkerSummaryStatusOpen.IsJobFinal() || !api.WorkerSummaryStatusOpen.IsResumable() {
		t.Fatal("open must be both job_final (single per-job delivery) and resumable (open envelope)")
	}
	if !api.WorkerSummaryStatusComplete.IsJobFinal() || api.WorkerSummaryStatusComplete.IsResumable() {
		t.Fatal("complete must be job_final and not resumable")
	}
	for _, midJob := range []api.WorkerSummaryStatus{api.WorkerSummaryStatusHeld, api.WorkerSummaryStatusNeedsDecision} {
		if midJob.IsJobFinal() || !midJob.IsResumable() {
			t.Fatalf("%s must be resumable and not job_final", midJob)
		}
	}
	if unknown := api.WorkerSummaryStatus("undeclared"); unknown.IsJobFinal() || unknown.IsResumable() {
		t.Fatal("unknown status must fail closed for both job_final and resumable")
	}

	messages, seedJob := newCardTestStore(t)
	parent, err := messages.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)
	seedJob(parent.ID, "job-open-1")
	seedJob(parent.ID, "job-complete-2")
	cards := NewCards(messages.Transcript, memoryTranscript{messages}, nil, nil)

	// Round 1: worker finishes with changes open on branch (status=open).
	testutil.FailErr(t, "ensure round 1 dispatch", cards.Ensure(t.Context(), parent.ID, WorkerDispatchRowInput{
		JobID: "job-open-1", AgentType: "implementer", ChildSessionID: "child-shared", ToolCallID: "call-open-1",
	}))
	beforeRound1, err := messages.Transcript.GetMessages(t.Context(), parent.ID)
	testutil.FailErr(t, "read round 1 dispatch", err)
	dispatch1, ok := EnqueuedTaskToolMessageForJob(beforeRound1, "job-open-1")
	if !ok {
		t.Fatal("round 1 dispatch row missing")
	}
	openEnv := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
		JobID: "job-open-1", ChildSessionID: "child-shared", AgentType: "implementer",
		State: string(api.WorkerSummaryStatusOpen), MergeStatus: string(api.WorkerMergeStatusPending),
		Summary: "Changes open on branch",
	})
	openSummary := &api.WorkerSummaryMeta{
		WorkerID: "job-open-1", ChildSessionID: "child-shared", AgentType: "implementer",
		Status: api.WorkerSummaryStatusOpen, Envelope: openEnv,
	}
	testutil.FailErr(t, "project round 1 open", cards.Project(t.Context(), parent.ID, "job-open-1", openSummary))
	// Replay same open outcome and replay with promoted/complete status on the same jobID must stay idempotent.
	testutil.FailErr(t, "replay round 1 open", cards.Project(t.Context(), parent.ID, "job-open-1", openSummary))
	promotedEnv := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
		JobID: "job-open-1", ChildSessionID: "child-shared", AgentType: "implementer",
		State: string(api.WorkerSummaryStatusComplete), MergeStatus: string(api.WorkerMergeStatusMerged),
		Summary: "Changes promoted",
	})
	testutil.FailErr(t, "replay round 1 complete", cards.Project(t.Context(), parent.ID, "job-open-1", &api.WorkerSummaryMeta{
		WorkerID: "job-open-1", ChildSessionID: "child-shared", AgentType: "implementer",
		Status: api.WorkerSummaryStatusComplete, Envelope: promotedEnv,
	}))

	kick1 := api.Message{
		ID: "kick-open-1", Role: api.MessageRoleUser, Origin: api.MessageOriginHost,
		Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted,
		Kind: api.MessageKindHostKick, HostSignalID: "worker.task.finished",
		Visibility: api.MessageVisibilityInternal, WorkerID: "job-open-1",
		Content: "Account.\n\nRound 1 open.",
		ContentParts: []api.MessageContentPart{
			{Content: "Account.", Origin: api.MessageOriginHost, Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted, Source: api.ContentSourceKickInstruction},
			{Content: "Round 1 open.", Origin: api.MessageOriginHost, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierTrusted, Source: api.ContentSourceWorkerResultData},
		},
	}
	testutil.FailErr(t, "append round 1 kick", messages.Transcript.AppendMessages(t.Context(), parent.ID, kick1))

	afterRound1, err := messages.Transcript.GetMessages(t.Context(), parent.ID)
	testutil.FailErr(t, "read after round 1", err)
	dispatch1After, ok := EnqueuedTaskToolMessageForJob(afterRound1, "job-open-1")
	if !ok || dispatch1After.ID != dispatch1.ID || dispatch1After.Content != dispatch1.Content {
		t.Fatalf("round 1 dispatch row mutated: before=%+v after=%+v", dispatch1, dispatch1After)
	}
	openRecID := WorkerCompletionMessageID(parent.ID, "job-open-1", "")
	hist1 := api.FilterProviderPromptHistory(afterRound1)
	openCount := 0
	for _, m := range hist1 {
		if m.ID == openRecID {
			openCount++
			if m.WorkerSummary == nil || m.WorkerSummary.Status != api.WorkerSummaryStatusOpen {
				t.Fatalf("round 1 completion record mutated on replay: %+v", m.WorkerSummary)
			}
		}
		if m.ID == kick1.ID {
			t.Fatalf("duplicate round 1 kick data row was not deduplicated by open completion record: %+v", hist1)
		}
	}
	if openCount != 1 {
		t.Fatalf("round 1 completion record count = %d, want 1", openCount)
	}
	tail1 := api.LiveHostSignalTailMessages(afterRound1)
	if len(tail1) != 1 || tail1[0].WorkerID != "job-open-1" {
		t.Fatalf("round 1 live tail = %+v, want live instruction for job-open-1", tail1)
	}
	notices1 := workercompletion.CurrentWorkerNotices(append(append([]api.Message(nil), afterRound1...), tail1...))
	if len(notices1) != 1 || notices1[0] != kick1.ID {
		t.Fatalf("round 1 CurrentWorkerNotices = %v, want [%s]", notices1, kick1.ID)
	}

	// Coordinator replies, then spawns follow-up Round 2 on the same child session that finishes complete.
	testutil.FailErr(t, "append assistant turn", messages.Transcript.AppendMessages(t.Context(), parent.ID, api.Message{
		ID: "asst-between", Role: api.MessageRoleAssistant, Content: "Continuing worker",
	}))
	testutil.FailErr(t, "ensure round 2 dispatch", cards.Ensure(t.Context(), parent.ID, WorkerDispatchRowInput{
		JobID: "job-complete-2", AgentType: "implementer", ChildSessionID: "child-shared", ToolCallID: "call-complete-2",
	}))
	completeEnv := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
		JobID: "job-complete-2", ChildSessionID: "child-shared", AgentType: "implementer",
		State: string(api.WorkerSummaryStatusComplete), Summary: "Finalized changes",
	})
	completeSummary := &api.WorkerSummaryMeta{
		WorkerID: "job-complete-2", ChildSessionID: "child-shared", AgentType: "implementer",
		Status: api.WorkerSummaryStatusComplete, Envelope: completeEnv,
	}
	testutil.FailErr(t, "project round 2 complete", cards.Project(t.Context(), parent.ID, "job-complete-2", completeSummary))
	testutil.FailErr(t, "replay round 2 complete", cards.Project(t.Context(), parent.ID, "job-complete-2", completeSummary))
	kick2 := api.Message{
		ID: "kick-complete-2", Role: api.MessageRoleUser, Origin: api.MessageOriginHost,
		Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted,
		Kind: api.MessageKindHostKick, HostSignalID: "worker.task.finished",
		Visibility: api.MessageVisibilityInternal, WorkerID: "job-complete-2",
		Content: "Account.\n\nRound 2 complete.",
		ContentParts: []api.MessageContentPart{
			{Content: "Account.", Origin: api.MessageOriginHost, Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted, Source: api.ContentSourceKickInstruction},
			{Content: "Round 2 complete.", Origin: api.MessageOriginHost, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierTrusted, Source: api.ContentSourceWorkerResultData},
		},
	}
	testutil.FailErr(t, "append round 2 kick", messages.Transcript.AppendMessages(t.Context(), parent.ID, kick2))

	afterRound2, err := messages.Transcript.GetMessages(t.Context(), parent.ID)
	testutil.FailErr(t, "read after round 2", err)
	completeRecID := WorkerCompletionMessageID(parent.ID, "job-complete-2", "")
	hist2 := api.FilterProviderPromptHistory(afterRound2)
	seenOpen, seenComplete := 0, 0
	for _, m := range hist2 {
		if m.ID == openRecID {
			seenOpen++
		}
		if m.ID == completeRecID {
			seenComplete++
		}
		if m.ID == kick1.ID || m.ID == kick2.ID {
			t.Fatalf("duplicate kick data row survived deduplication: %s", m.ID)
		}
	}
	if seenOpen != 1 || seenComplete != 1 {
		t.Fatalf("projected history completion counts: open=%d complete=%d, want 1 and 1", seenOpen, seenComplete)
	}
	tail2 := api.LiveHostSignalTailMessages(afterRound2)
	if len(tail2) != 1 || tail2[0].WorkerID != "job-complete-2" {
		t.Fatalf("round 2 live tail = %+v, want live instruction for job-complete-2", tail2)
	}
	notices2 := workercompletion.CurrentWorkerNotices(append(append([]api.Message(nil), afterRound2...), tail2...))
	if len(notices2) != 1 || notices2[0] != kick2.ID {
		t.Fatalf("round 2 CurrentWorkerNotices = %v, want [%s]", notices2, kick2.ID)
	}
}
