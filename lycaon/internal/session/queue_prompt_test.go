package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testtool"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/oartest"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

type queueRoundWorkerQueue struct {
	unboundWorkerTasks
	jobs []api.WorkerTask
}

type batchClaimFailStore struct {
	store.SubmissionRepository
	err error
}

type receiptTransitionStore struct {
	store.SubmissionRepository
	mu          sync.Mutex
	transitions []string
}

func (s *receiptTransitionStore) ClaimPromptSubmission(ctx context.Context, id string) (*store.PromptSubmission, bool, error) {
	row, claimed, err := s.SubmissionRepository.ClaimPromptSubmission(ctx, id)
	if claimed {
		s.recordTransition("claim:" + id)
	}
	return row, claimed, err
}

func (s *receiptTransitionStore) ClaimPromptSubmissions(ctx context.Context, ids []string) ([]store.PromptSubmission, bool, error) {
	rows, claimed, err := s.SubmissionRepository.ClaimPromptSubmissions(ctx, ids)
	if claimed {
		for _, id := range ids {
			s.recordTransition("claim:" + id)
		}
	}
	return rows, claimed, err
}

func (s *receiptTransitionStore) FinishPromptSubmission(ctx context.Context, id, token string, status store.PromptSubmissionStatus, result string, failure store.PromptSubmissionFailure) error {
	err := s.SubmissionRepository.FinishPromptSubmission(ctx, id, token, status, result, failure)
	if err == nil {
		s.recordTransition("finish:" + id)
	}
	return err
}

func (s *receiptTransitionStore) recordTransition(value string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.transitions = append(s.transitions, value)
}

func (s *batchClaimFailStore) ClaimPromptSubmissions(context.Context, []string) ([]store.PromptSubmission, bool, error) {
	return nil, false, s.err
}

func (q *queueRoundWorkerQueue) ListPendingOverlaysForParent(ctx context.Context, projectID, parentSessionID string) ([]api.WorkerTask, error) {
	return q.ListBySession(ctx, projectID, parentSessionID, api.WorkerStatusComplete)
}

func (q *queueRoundWorkerQueue) ListBySession(_ context.Context, projectID, sessionID string, status ...api.WorkerStatus) ([]api.WorkerTask, error) {
	var out []api.WorkerTask
	for _, job := range q.jobs {
		if job.ProjectID != projectID || job.ParentSessionID != sessionID {
			continue
		}
		for _, st := range status {
			if job.Status == st {
				out = append(out, job)
				break
			}
		}
	}
	return out, nil
}

func (q *queueRoundWorkerQueue) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	task, found := q.Get(id)
	return task, found, nil
}

func (q *queueRoundWorkerQueue) Get(jobID string) (*api.WorkerTask, bool) {
	for _, job := range q.jobs {
		if job.ID == jobID {
			cp := job
			return &cp, true
		}
	}
	return nil, false
}

func TestRunPromptSubmissionEnqueuesWhileBusy(t *testing.T) {
	ctx := context.Background()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	operationID := uuid.NewString()
	row, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, operationID, map[string]string{"text": "do this next"}, promptinput.Input{TurnKind: turnkind.User, Text: "do this next"})
	testutil.FailErr(t, "admit prompt", err)

	_, release := mgr.Submissions.LockDispatch(ctx, sess.ID)
	defer release()

	resp, err := mgr.Submissions.RunPromptSubmission(ctx, row.ID)
	if err != nil {
		t.Fatalf("RunPromptSubmission while busy returned error: %v", err)
	}
	if resp == nil {
		t.Fatal("expected a non-nil response for an enqueued submission")
	}
	draft := mgr.RewindRuntime.Queue.Snapshot(sess.ID)
	if len(draft.QueueItems) != 1 || draft.QueueItems[0].Text != "do this next" || draft.QueueItems[0].ID != row.ID {
		t.Fatalf("submission did not enqueue under its id: %+v", draft.QueueItems)
	}
	stored, err := mgr.Submissions.GetPromptSubmission(ctx, row.ID)
	testutil.FailErr(t, "get submission", err)
	if stored.Status != store.PromptSubmissionQueued {
		t.Fatalf("receipt status = %s, want queued while waiting in the draft", stored.Status)
	}

	// Replay keeps one draft item.
	if _, err := mgr.Submissions.RunPromptSubmission(ctx, row.ID); err != nil {
		t.Fatalf("replayed RunPromptSubmission returned error: %v", err)
	}
	if got := mgr.RewindRuntime.Queue.Snapshot(sess.ID); len(got.QueueItems) != 1 {
		t.Fatalf("replay duplicated the draft item: %+v", got.QueueItems)
	}
}

func TestRunPromptSubmissionRoutesConcurrentReceiptsInAdmissionOrder(t *testing.T) {
	ctx := context.Background()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	base := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)
	inputs := []struct {
		id   string
		text string
		at   time.Time
	}{
		{id: uuid.NewString(), text: "accepted first", at: base},
		{id: uuid.NewString(), text: "accepted second", at: base.Add(time.Second)},
	}
	for _, item := range inputs {
		raw, marshalErr := json.Marshal(promptinput.Input{TurnKind: turnkind.User, Text: item.text})
		testutil.FailErr(t, "encode input", marshalErr)
		_, _, putErr := st.Submissions.PutPromptSubmission(ctx, store.PromptSubmission{
			ID: item.id, SessionID: sess.ID, ProjectID: sess.ProjectID,
			InputDigest: item.id, InputJSON: string(raw), Origin: store.PromptSubmissionOriginUser, SubmittedBy: sess.OwnerPersonID,
			CreatedAt: item.at,
		})
		testutil.FailErr(t, "put prompt submission", putErr)
	}

	lock := mgr.Runner.Execution.Prompt.Acquire(sess.ID)
	lock.Lock()
	defer lock.Unlock()
	_, err = mgr.Submissions.RunPromptSubmission(ctx, inputs[1].id)
	testutil.FailErr(t, "run later receipt", err)

	draft := mgr.RewindRuntime.Queue.Snapshot(sess.ID)
	if len(draft.QueueItems) != 2 || draft.QueueItems[0].ID != inputs[0].id || draft.QueueItems[1].ID != inputs[1].id {
		t.Fatalf("draft order = %+v, want durable admission order", draft.QueueItems)
	}
}

func TestNextReceiptClaimsOnlyAfterPriorReceiptIsTerminal(t *testing.T) {
	ctx := context.Background()
	repositories := storetest.New(t, testdbseed.DefaultProjectID)
	st := &receiptTransitionStore{SubmissionRepository: repositories.Submissions}
	repositories.Submissions = st
	registry := toolstest.NewRegistry()
	mgr := NewHost(repositories, Models{Client: llm.NewMockProvider(testMockConfig(t)), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, registry)
	oartest.InstallCloseoutPolicy(t, mgr)
	mgr.Coordinator.Guards.SetToolMetadata(testtool.RegistryInvoker{Registry: registry})
	mgr.SetDataDir(t.TempDir())
	sess, err := repositories.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	firstInput := promptinput.Input{TurnKind: turnkind.User, ContentParts: []api.MessageContentPart{{
		Content: "first", Origin: api.MessageOriginUser,
		Authority: api.ContentAuthorityUser, TrustTier: api.ContentTrustTierTrusted,
	}}}
	first, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), "first", firstInput)
	testutil.FailErr(t, "admit first", err)
	second, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), "second", promptinput.Input{TurnKind: turnkind.User, Text: "second"})
	testutil.FailErr(t, "admit second", err)

	_, err = mgr.Submissions.RunPromptSubmission(ctx, first.ID)
	testutil.FailErr(t, "run first", err)

	st.mu.Lock()
	got := append([]string(nil), st.transitions...)
	st.mu.Unlock()
	want := []string{"claim:" + first.ID, "finish:" + first.ID, "claim:" + second.ID, "finish:" + second.ID}
	if len(got) != len(want) {
		t.Fatalf("receipt transitions = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("receipt transitions = %v, want %v", got, want)
		}
	}
}

func TestMalformedReceiptFailsThenDispatcherRunsNextReceipt(t *testing.T) {
	ctx := context.Background()
	repositories := storetest.New(t, testdbseed.DefaultProjectID)
	st := &receiptTransitionStore{SubmissionRepository: repositories.Submissions}
	repositories.Submissions = st
	registry := toolstest.NewRegistry()
	mgr := NewHost(repositories, Models{Client: llm.NewMockProvider(testMockConfig(t)), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, registry)
	oartest.InstallCloseoutPolicy(t, mgr)
	mgr.Coordinator.Guards.SetToolMetadata(testtool.RegistryInvoker{Registry: registry})
	mgr.SetDataDir(t.TempDir())
	sess, err := repositories.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	firstID := uuid.NewString()
	first, _, err := st.PutPromptSubmission(ctx, store.PromptSubmission{
		ID: firstID, SessionID: sess.ID, ProjectID: sess.ProjectID,
		InputDigest: firstID, InputJSON: `"invalid prompt input"`, Origin: store.PromptSubmissionOriginUser, SubmittedBy: sess.OwnerPersonID,
	})
	testutil.FailErr(t, "put malformed receipt", err)
	second, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), "second", promptinput.Input{TurnKind: turnkind.User, Text: "second"})
	testutil.FailErr(t, "admit second", err)

	if _, runErr := mgr.Submissions.RunPromptSubmission(ctx, first.ID); runErr == nil {
		t.Fatal("malformed receipt unexpectedly succeeded")
	}

	first, err = st.GetPromptSubmission(ctx, first.ID)
	testutil.FailErr(t, "get malformed receipt", err)
	if first.Status != store.PromptSubmissionFailed {
		t.Fatalf("malformed receipt status = %s, want failed", first.Status)
	}
	second, err = st.GetPromptSubmission(ctx, second.ID)
	testutil.FailErr(t, "get next receipt", err)
	if second.Status != store.PromptSubmissionComplete {
		t.Fatalf("next receipt status = %s, want complete", second.Status)
	}
}

func TestQueueDrainRunsSubmissionReceiptLifecycle(t *testing.T) {
	mgr, st := newTestManager(t)
	ctx := context.Background()
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	operationID := uuid.NewString()
	row, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, operationID, map[string]string{"text": "queued work"}, promptinput.Input{TurnKind: turnkind.User, Text: "queued work"})
	testutil.FailErr(t, "admit prompt", err)

	func() {
		lock := mgr.Runner.Execution.Prompt.Acquire(sess.ID)
		lock.Lock()
		defer lock.Unlock()
		if _, err := mgr.Submissions.RunPromptSubmission(ctx, row.ID); err != nil {
			t.Fatalf("RunPromptSubmission while busy: %v", err)
		}
	}()

	mgr.Submissions.DrainQueue(ctx, sess.ID)

	if got := mgr.RewindRuntime.Queue.Snapshot(sess.ID); len(got.QueueItems) != 0 {
		t.Fatalf("drain left items: %+v", got.QueueItems)
	}
	stored, err := mgr.Submissions.GetPromptSubmission(ctx, row.ID)
	testutil.FailErr(t, "get submission", err)
	if stored.Status != store.PromptSubmissionComplete {
		t.Fatalf("receipt status = %s (error %q), want complete after drain", stored.Status, stored.Error)
	}
	msgs, err := mgr.Runner.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "get messages", err)
	if len(msgs) == 0 || msgs[0].Role != api.MessageRoleUser || msgs[0].Content != "queued work" {
		t.Fatalf("queued turn did not run as the user prompt: %+v", msgs)
	}
}

func TestTakeQueuedSendPersistsContinuationWithoutOpeningNewTurn(t *testing.T) {
	ctx := t.Context()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "append opening user turn", st.Transcript.AppendMessages(ctx, sess.ID, api.Message{
		ID: uuid.NewString(), Role: api.MessageRoleUser, Content: "Start with old.go",
		Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser,
		TrustTier: api.ContentTrustTierTrusted, Visibility: api.MessageVisibilityTranscript,
	}))
	testutil.FailErr(t, "mark session busy", st.Sessions.UpdateSession(ctx, sess.ID, func(current *api.Session) {
		current.Status = api.SessionStatusBusy
	}))
	row, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), "send", promptinput.Input{TurnKind: turnkind.User, Text: "Use new.go instead"})
	testutil.FailErr(t, "admit queued prompt", err)
	draft := mgr.RewindRuntime.Queue.AppendOrdered(sess.ID, row.ID, row.SubmittedBy, "Use new.go instead", row.AdmissionSeq, row.CreatedAt, nil)
	draft, err = mgr.Chats.Drafts.Send(ctx, sess.ID, draft.Revision)
	testutil.FailErr(t, "request send", err)
	if !draft.Sending {
		t.Fatal("send reservation was not exposed in the draft")
	}

	messages, err := mgr.Submissions.TakeSend(ctx, sess.ID)
	testutil.FailErr(t, "take queued send", err)
	if len(messages) != 1 {
		t.Fatalf("sent messages = %d want 1", len(messages))
	}
	if messages[0].ID != row.ID || messages[0].Kind != api.MessageKindUserContinuation || messages[0].Content != "Use new.go instead" {
		t.Fatalf("sent continuation = %+v", messages[0])
	}
	if api.IsUserIntentMessage(messages[0]) || !api.IsUserInstructionMessage(messages[0]) {
		t.Fatalf("continuation boundary classification is wrong: %+v", messages[0])
	}
	turnSource, err := st.Transcript.ReadSourceTurn(ctx, sess.ID, 0)
	turn := turnSource.Number
	testutil.FailErr(t, "read user turn ordinal", err)
	if turn != 1 {
		t.Fatalf("user turn ordinal = %d want 1", turn)
	}
	stored, err := st.Submissions.GetPromptSubmission(ctx, row.ID)
	testutil.FailErr(t, "read prompt receipt", err)
	if stored.Status != store.PromptSubmissionComplete {
		t.Fatalf("prompt receipt = %s want complete", stored.Status)
	}
	if after := mgr.Chats.Drafts.Snapshot(sess.ID); after.Sending || len(after.QueueItems) != 0 {
		t.Fatalf("queue after send = %+v", after)
	}
}

func TestQueueSendWithoutActivePromptLoopStartsContinuationCycle(t *testing.T) {
	ctx := t.Context()
	mgr, st := newTestManager(t)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "append opening user turn", st.Transcript.AppendMessages(ctx, sess.ID, api.Message{
		ID: uuid.NewString(), Role: api.MessageRoleUser, Content: "Begin the work",
		Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser,
		TrustTier: api.ContentTrustTierTrusted, Visibility: api.MessageVisibilityTranscript,
	}))
	testutil.FailErr(t, "mark session busy", st.Sessions.UpdateSession(ctx, sess.ID, func(current *api.Session) {
		current.Status = api.SessionStatusBusy
	}))
	row, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), "send", promptinput.Input{TurnKind: turnkind.User, Text: "Change the approach"})
	testutil.FailErr(t, "admit queued prompt", err)
	draft := mgr.RewindRuntime.Queue.AppendOrdered(sess.ID, row.ID, row.SubmittedBy, "Change the approach", row.AdmissionSeq, row.CreatedAt, nil)
	_, err = mgr.Chats.Drafts.Send(ctx, sess.ID, draft.Revision)
	testutil.FailErr(t, "request send", err)
	persisted, err := st.Submissions.GetPromptSubmission(ctx, row.ID)
	testutil.FailErr(t, "read reserved receipt", err)
	var persistedInput promptinput.Input
	testutil.FailErr(t, "decode reserved receipt", json.Unmarshal([]byte(persisted.InputJSON), &persistedInput))
	if !persistedInput.Continuation {
		t.Fatal("send reservation did not persist continuation recovery intent")
	}

	drained, err := mgr.Submissions.DrainNext(ctx, sess.ID)
	testutil.FailErr(t, "drain continuation", err)
	if !drained {
		t.Fatal("reserved send was not drained")
	}
	messages, err := st.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "read messages", err)
	found := false
	for _, message := range messages {
		if message.ID == row.ID {
			found = true
			if message.Kind != api.MessageKindUserContinuation {
				t.Fatalf("queued message kind = %q want user_continuation", message.Kind)
			}
		}
	}
	if !found {
		t.Fatalf("continuation row %s missing from transcript", row.ID)
	}
	turnSource, err := st.Transcript.ReadSourceTurn(ctx, sess.ID, 0)
	turn := turnSource.Number
	testutil.FailErr(t, "read user turn ordinal", err)
	if turn != 1 {
		t.Fatalf("user turn ordinal = %d want 1", turn)
	}
}

func TestQueueRemoveCancelsSubmissionReceipt(t *testing.T) {
	ctx := context.Background()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	row, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), map[string]string{"text": "drop me"}, promptinput.Input{TurnKind: turnkind.User, Text: "drop me"})
	testutil.FailErr(t, "admit prompt", err)
	func() {
		lock := mgr.Runner.Execution.Prompt.Acquire(sess.ID)
		lock.Lock()
		defer lock.Unlock()
		_, err := mgr.Submissions.RunPromptSubmission(ctx, row.ID)
		testutil.FailErr(t, "enqueue submission", err)
	}()

	draft := mgr.RewindRuntime.Queue.Snapshot(sess.ID)
	if _, err := mgr.Chats.Drafts.Remove(ctx, sess.ID, draft.Revision, []string{row.ID}); err != nil {
		testutil.FailErr(t, "queue remove", err)
	}
	stored, err := mgr.Submissions.GetPromptSubmission(ctx, row.ID)
	testutil.FailErr(t, "get submission", err)
	if stored.Status != store.PromptSubmissionCanceled {
		t.Fatalf("receipt status = %s, want canceled after removal", stored.Status)
	}
}

func TestMixedContentReceiptWaitsForPriorWorkerCycle(t *testing.T) {
	ctx := context.Background()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	dir := t.TempDir()
	testdbseed.BindSessionWorkspace(t, st.DB(), sess.ID, dir)
	mgr.SetWorkerQueue(&queueRoundWorkerQueue{jobs: []api.WorkerTask{{
		ID: "job-1", ParentSessionID: sess.ID, ProjectID: testdbseed.DefaultProjectID,
		WorkspacePath: dir, Status: api.WorkerStatusRunning,
	}}}, nil, nil)
	row, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), "mixed", promptinput.Input{TurnKind: turnkind.User,
		Text: "inspect image", ArtifactIDs: []string{"artifact-1"},
	})
	testutil.FailErr(t, "admit mixed prompt", err)

	resp, err := mgr.Submissions.RunPromptSubmission(ctx, row.ID)
	testutil.FailErr(t, "route mixed prompt", err)
	if resp == nil || resp.MessageID != "" {
		t.Fatalf("response = %+v, want accepted queued response", resp)
	}
	stored, err := st.Submissions.GetPromptSubmission(ctx, row.ID)
	testutil.FailErr(t, "get mixed receipt", err)
	if stored.Status != store.PromptSubmissionQueued {
		t.Fatalf("mixed receipt status = %s, want queued while prior worker cycle runs", stored.Status)
	}
}

func TestQueueableReceiptJoinsDraftWhilePriorWorkerCycleRuns(t *testing.T) {
	ctx := context.Background()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	dir := t.TempDir()
	testdbseed.BindSessionWorkspace(t, st.DB(), sess.ID, dir)
	mgr.SetWorkerQueue(&queueRoundWorkerQueue{jobs: []api.WorkerTask{{
		ID: "job-1", ParentSessionID: sess.ID, ProjectID: testdbseed.DefaultProjectID,
		WorkspacePath: dir, Status: api.WorkerStatusRunning,
	}}}, nil, nil)
	row, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), "next", promptinput.Input{TurnKind: turnkind.User, Text: "run next"})
	testutil.FailErr(t, "admit prompt", err)

	resp, err := mgr.Submissions.RunPromptSubmission(ctx, row.ID)
	testutil.FailErr(t, "route prompt", err)
	if resp == nil || resp.MessageID != "" {
		t.Fatalf("response = %+v, want accepted queued response", resp)
	}
	draft := mgr.RewindRuntime.Queue.Snapshot(sess.ID)
	if len(draft.QueueItems) != 1 || draft.QueueItems[0].ID != row.ID {
		t.Fatalf("draft = %+v, want waiting receipt", draft.QueueItems)
	}
}

func TestQueueRoundCompleteRequiresIdleWorkerCycle(t *testing.T) {
	ctx := context.Background()
	store := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(store, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())

	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{
		Posture: api.SessionPostureBuild,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	dir := t.TempDir()
	testdbseed.BindSessionWorkspace(t, store.DB(), sess.ID, dir)

	workers := &queueRoundWorkerQueue{}
	mgr.SetWorkerQueue(workers, nil, nil)

	if !mgr.Admission.RoundComplete(ctx, sess.ID) {
		t.Fatal("expected complete with no workers")
	}

	workers.jobs = append(workers.jobs, api.WorkerTask{
		ID:              "job-1",
		ParentSessionID: sess.ID,
		ProjectID:       testdbseed.DefaultProjectID, WorkspacePath: dir,
		Status: api.WorkerStatusPending,
	})

	if mgr.Admission.RoundComplete(ctx, sess.ID) {
		t.Fatal("expected incomplete while workers in flight")
	}
}

func TestDrainQueuedNextTurnRespectsHold(t *testing.T) {
	mgr, sessions := newTestManager(t)
	ctx := context.Background()
	sess, err := sessions.Sessions.Create(ctx, api.CreateSessionRequest{
		Posture: api.SessionPostureBuild,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)

	row, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), "queued", promptinput.Input{TurnKind: turnkind.User, Text: "queued"})
	testutil.FailErr(t, "admit queued prompt", err)
	draft := mgr.RewindRuntime.Queue.AppendOrdered(sess.ID, row.ID, row.SubmittedBy, "queued", 0, time.Time{}, nil)
	held, err := mgr.RewindRuntime.Queue.SetHold(sess.ID, draft.Revision, true, nil)
	testutil.FailErr(t, "hold queue", err)

	if ran, err := mgr.Submissions.DrainNext(ctx, sess.ID); err != nil || ran {
		t.Fatalf("DrainNext while held = (%v, %v), want (false, nil)", ran, err)
	}
	if got := mgr.RewindRuntime.Queue.Snapshot(sess.ID); len(got.QueueItems) != 1 {
		t.Fatalf("hold should have suppressed drain, draft = %+v", got.QueueItems)
	}
	storedRow, err := sessions.Submissions.GetPromptSubmission(ctx, row.ID)
	testutil.FailErr(t, "get held submission receipt", err)
	if storedRow.Status != store.PromptSubmissionQueued {
		t.Fatalf("held submission status = %q, want %q", storedRow.Status, store.PromptSubmissionQueued)
	}

	// Releasing hold lets the exact same claimable receipt drain and run.
	_, err = mgr.RewindRuntime.Queue.SetHold(sess.ID, held.Revision, false, nil)
	testutil.FailErr(t, "release hold", err)
	if ran, err := mgr.Submissions.DrainNext(ctx, sess.ID); err != nil || !ran {
		t.Fatalf("DrainNext after releasing hold = (%v, %v), want (true, nil)", ran, err)
	}
	if got := mgr.RewindRuntime.Queue.Snapshot(sess.ID); len(got.QueueItems) != 0 {
		t.Fatalf("released drain left items: %+v", got.QueueItems)
	}
}

func TestDrainQueueRunsQueuedTurn(t *testing.T) {
	mgr, sessions := newTestManager(t)
	ctx := context.Background()
	sess, err := sessions.Sessions.Create(ctx, api.CreateSessionRequest{
		Posture: api.SessionPostureBuild,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)

	row, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), "queued work", promptinput.Input{TurnKind: turnkind.User, Text: "queued work"})
	testutil.FailErr(t, "admit queued prompt", err)
	mgr.RewindRuntime.Queue.AppendOrdered(sess.ID, row.ID, row.SubmittedBy, "queued work", 0, time.Time{}, nil)
	mgr.Submissions.DrainQueue(ctx, sess.ID)

	if got := mgr.RewindRuntime.Queue.Snapshot(sess.ID); len(got.QueueItems) != 0 {
		t.Fatalf("drain left items: %+v", got.QueueItems)
	}
	msgs, err := mgr.Runner.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "get messages", err)
	if len(msgs) < 2 {
		t.Fatalf("queued turn did not run, messages = %d", len(msgs))
	}
	if msgs[0].Role != api.MessageRoleUser || msgs[0].Content != "queued work" {
		t.Fatalf("first message is not the queued user prompt: %+v", msgs[0])
	}
	closed, err := mgr.Submissions.GetPromptSubmission(ctx, row.ID)
	testutil.FailErr(t, "get drained receipt", err)
	if closed.Status != store.PromptSubmissionComplete {
		t.Fatalf("drained receipt status = %s, want complete", closed.Status)
	}
}

func TestDrainQueueRetainsItemWithoutReceipt(t *testing.T) {
	mgr, sessions := newTestManager(t)
	ctx := context.Background()
	sess, err := sessions.Sessions.Create(ctx, api.CreateSessionRequest{
		Posture: api.SessionPostureBuild,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)

	mgr.RewindRuntime.Queue.AppendOrdered(sess.ID, "", testutil.HostOwner().ID, "orphan work", 0, time.Time{}, nil)
	mgr.Submissions.DrainQueue(ctx, sess.ID)
	if draft := mgr.RewindRuntime.Queue.Snapshot(sess.ID); len(draft.QueueItems) != 1 || draft.QueueItems[0].Text != "orphan work" {
		t.Fatalf("receiptless item disappeared from draft: %+v", draft.QueueItems)
	}

	msgs, err := mgr.Runner.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "get messages", err)
	if len(msgs) != 0 {
		t.Fatalf("receiptless item ran anyway, messages = %d", len(msgs))
	}
}

func TestDrainQueueRetainsDraftWhenReceiptClaimFails(t *testing.T) {
	ctx := context.Background()
	wantErr := errors.New("receipt store unavailable")
	repositories := storetest.New(t, testdbseed.DefaultProjectID)
	st := &batchClaimFailStore{SubmissionRepository: repositories.Submissions, err: wantErr}
	repositories.Submissions = st
	mgr := NewHost(repositories, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	sess, err := repositories.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	row, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), "queued work", promptinput.Input{TurnKind: turnkind.User, Text: "queued work"})
	testutil.FailErr(t, "admit prompt", err)
	draft := mgr.RewindRuntime.Queue.AppendOrdered(sess.ID, row.ID, row.SubmittedBy, "queued work", row.AdmissionSeq, row.CreatedAt, nil)

	mgr.Submissions.DrainQueue(ctx, sess.ID)

	after := mgr.RewindRuntime.Queue.Snapshot(sess.ID)
	if after.Revision != draft.Revision || len(after.QueueItems) != 1 || after.QueueItems[0].ID != row.ID {
		t.Fatalf("failed claim changed draft: before=%+v after=%+v", draft, after)
	}
	stored, err := mgr.Submissions.GetPromptSubmission(ctx, row.ID)
	testutil.FailErr(t, "get prompt submission", err)
	if stored.Status != store.PromptSubmissionQueued {
		t.Fatalf("receipt status = %s, want queued after failed atomic claim", stored.Status)
	}
}

func TestQueueHeadWaitsForEarlierMixedContentReceipt(t *testing.T) {
	ctx := context.Background()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	base := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)

	put := func(id string, in promptinput.Input, at time.Time) *store.PromptSubmission {
		raw, marshalErr := json.Marshal(in)
		testutil.FailErr(t, "encode prompt input", marshalErr)
		row, _, putErr := st.Submissions.PutPromptSubmission(ctx, store.PromptSubmission{
			ID: id, SessionID: sess.ID, ProjectID: sess.ProjectID, InputDigest: id,
			InputJSON: string(raw), Origin: store.PromptSubmissionOriginUser, SubmittedBy: sess.OwnerPersonID, CreatedAt: at,
		})
		testutil.FailErr(t, "put prompt submission", putErr)
		return row
	}
	mixed := put(uuid.NewString(), promptinput.Input{TurnKind: turnkind.User, Text: "inspect image", ArtifactIDs: []string{"artifact-1"}}, base)
	text := put(uuid.NewString(), promptinput.Input{TurnKind: turnkind.User, Text: "run second"}, base.Add(time.Second))
	mgr.RewindRuntime.Queue.AppendOrdered(sess.ID, text.ID, text.SubmittedBy, "run second", text.AdmissionSeq, text.CreatedAt, nil)

	dispatchable, err := mgr.Submissions.HeadDispatchable(ctx, sess.ID)
	testutil.FailErr(t, "check queue head", err)
	if dispatchable {
		t.Fatal("text draft became dispatchable before the mixed-content receipt")
	}

	draft := mgr.RewindRuntime.Queue.Snapshot(sess.ID)
	if len(draft.QueueItems) != 1 || draft.QueueItems[0].ID != text.ID {
		t.Fatalf("later text draft changed while mixed receipt was first: %+v", draft.QueueItems)
	}
	for _, id := range []string{mixed.ID, text.ID} {
		row, getErr := st.Submissions.GetPromptSubmission(ctx, id)
		testutil.FailErr(t, "get queued prompt submission", getErr)
		if row.Status != store.PromptSubmissionQueued {
			t.Fatalf("submission %s status = %s, want queued", id, row.Status)
		}
	}
}

func TestDrainQueueReplaysStoredInput(t *testing.T) {
	mgr, sessions := newTestManager(t)
	ctx := context.Background()
	sess, err := sessions.Sessions.Create(ctx, api.CreateSessionRequest{
		Posture: api.SessionPostureBuild,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)

	stored := promptinput.Input{TurnKind: turnkind.User, Text: "stored prose"}
	row, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), stored, stored)
	testutil.FailErr(t, "admit queued prompt", err)
	// The receipt records executable input.
	mgr.RewindRuntime.Queue.AppendOrdered(sess.ID, row.ID, row.SubmittedBy, "stale draft preview", 0, time.Time{}, nil)
	mgr.Submissions.DrainQueue(ctx, sess.ID)

	msgs, err := mgr.Runner.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "get messages", err)
	if len(msgs) == 0 || msgs[0].Content != "stored prose" {
		t.Fatalf("turn did not run from the stored input, messages = %+v", msgs)
	}
}

func TestQueueUpdateTextRewritesStoredInput(t *testing.T) {
	mgr, sessions := newTestManager(t)
	ctx := context.Background()
	sess, err := sessions.Sessions.Create(ctx, api.CreateSessionRequest{
		Posture: api.SessionPostureBuild,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)

	row, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), "first draft", promptinput.Input{TurnKind: turnkind.User, Text: "first draft"})
	testutil.FailErr(t, "admit queued prompt", err)
	draft := mgr.RewindRuntime.Queue.AppendOrdered(sess.ID, row.ID, row.SubmittedBy, "first draft", 0, time.Time{}, nil)

	_, err = mgr.Chats.Drafts.UpdateText(ctx, sess.ID, draft.Revision, row.ID, "edited text")
	testutil.FailErr(t, "queue update text", err)

	stored, err := mgr.Submissions.GetPromptSubmission(ctx, row.ID)
	testutil.FailErr(t, "get edited receipt", err)
	var in promptinput.Input
	testutil.FailErr(t, "decode stored input", json.Unmarshal([]byte(stored.InputJSON), &in))
	if in.Text != "edited text" {
		t.Fatalf("stored input text = %q, want the edited text", in.Text)
	}

	mgr.Submissions.DrainQueue(ctx, sess.ID)
	msgs, err := mgr.Runner.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "get messages", err)
	if len(msgs) == 0 || msgs[0].Content != "edited text" {
		t.Fatalf("drain ran the pre-edit text: %+v", msgs)
	}
}

func TestCoalescePromptInputs(t *testing.T) {
	got := promptinput.Coalesce([]promptinput.Input{
		{Text: "a"}, {Text: "b"}, {Text: "  "}, {Text: "c"},
	})
	want := "a\n\nb\n\nc"
	if got.Text != want {
		t.Fatalf("coalesce = %q, want %q", got.Text, want)
	}
}

// unreadableHold fails every read of a stored hold while broken is set.
type unreadableHold struct {
	store.SubmissionRepository
	broken bool
}

func (u *unreadableHold) QueueHold(ctx context.Context, sessionID string) (store.QueueHoldState, error) {
	if u.broken {
		return store.QueueHoldState{}, errors.New("the hold cannot be read")
	}
	return u.SubmissionRepository.QueueHold(ctx, sessionID)
}

// A queue whose hold cannot be read waits and says so; once it can be read, it
// goes on as it was left.
func TestAQueueWithAnUnreadableHoldWaits(t *testing.T) {
	for _, paused := range []bool{true, false} {
		t.Run(fmt.Sprintf("paused=%v", paused), func(t *testing.T) {
			ctx := t.Context()
			repos := storetest.New(t, testdbseed.DefaultProjectID)
			holds := &unreadableHold{SubmissionRepository: repos.Submissions}
			repos.Submissions = holds
			mgr := newTestManagerWithStore(t, repos)
			sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			testdbseed.BindSessionWorkspace(t, repos.DB(), sess.ID, t.TempDir())
			row, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), "prompt", promptinput.Input{TurnKind: turnkind.User, Text: "Read main.go."})
			testutil.FailErr(t, "admit the prompt", err)
			testutil.FailErr(t, "place the draft", mgr.Submissions.RouteDraft(ctx, row, "Read main.go."))
			_, err = mgr.Chats.Drafts.SetHold(ctx, sess.ID, mgr.Chats.Drafts.Snapshot(sess.ID).Revision, paused)
			testutil.FailErr(t, "set the pause", err)

			after := newTestManagerWithStore(t, repos)
			for _, broken := range []bool{true, false} {
				holds.broken = broken
				testutil.FailErr(t, "drain", after.Submissions.DrainPromptSubmissions(ctx, sess.ID))
				waits := broken || paused
				draft := after.Chats.Drafts.Snapshot(sess.ID)
				if draft.Hold != waits || (len(draft.QueueItems) == 1) != waits {
					t.Errorf("unreadable=%v: queue = %+v, want it to wait: %v", broken, draft, waits)
				}
				if asked := userTexts(t, repos, sess.ID); (len(asked) == 0) != waits {
					t.Errorf("unreadable=%v: asked %q", broken, asked)
				}
			}
		})
	}
}

// A queue that a person paused starts nothing until the person lets it go,
// however often the app restarts in between.
func TestAPausedQueueStaysPausedAcrossRestarts(t *testing.T) {
	for waiting := 1; waiting <= 3; waiting++ {
		for _, paused := range []bool{true, false} {
			t.Run(fmt.Sprintf("%d waiting, paused=%v", waiting, paused), func(t *testing.T) {
				ctx := t.Context()
				mgr, repos := newTestManager(t)
				sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
				testutil.FailErr(t, "create session", err)
				testdbseed.BindSessionWorkspace(t, repos.DB(), sess.ID, t.TempDir())
				var texts []string
				for i := range waiting {
					text := fmt.Sprintf("Prompt %d.", i+1)
					row, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), text, promptinput.Input{TurnKind: turnkind.User, Text: text})
					testutil.FailErr(t, "admit the prompt", err)
					testutil.FailErr(t, "place the draft", mgr.Submissions.RouteDraft(ctx, row, text))
					texts = append(texts, text)
				}
				_, err = mgr.Chats.Drafts.SetHold(ctx, sess.ID, mgr.Chats.Drafts.Snapshot(sess.ID).Revision, paused)
				testutil.FailErr(t, "set the pause", err)

				asked := func() []string { return userTexts(t, repos, sess.ID) }
				start := func() {
					mgr = newTestManagerWithStore(t, repos)
					_, err := mgr.Submissions.RecoverPromptSubmissions(ctx)
					testutil.FailErr(t, "recover the prompts", err)
					testutil.FailErr(t, "drain after the start", mgr.Submissions.DrainPromptSubmissions(ctx, sess.ID))
				}
				for restart := range 2 {
					start()
					if !paused {
						break
					}
					if got := asked(); len(got) != 0 {
						t.Fatalf("restart %d started the paused prompts %q", restart+1, got)
					}
					draft := mgr.Chats.Drafts.Snapshot(sess.ID)
					if !draft.Hold || len(draft.QueueItems) != waiting {
						t.Fatalf("restart %d shows the queue as %+v, want it paused with %d prompts", restart+1, draft, waiting)
					}
				}
				if paused {
					_, err = mgr.Chats.Drafts.SetHold(ctx, sess.ID, mgr.Chats.Drafts.Snapshot(sess.ID).Revision, false)
					testutil.FailErr(t, "end the pause", err)
					testutil.FailErr(t, "drain after the pause", mgr.Submissions.DrainPromptSubmissions(ctx, sess.ID))
				}
				if got := asked(); !slices.Equal(got, texts) {
					t.Fatalf("asked %q, want each waiting prompt once: %q", got, texts)
				}
			})
		}
	}
}

type failingQueuedList struct {
	store.SubmissionRepository
	broken bool
}

func (f *failingQueuedList) ListQueuedUserPromptSubmissions(ctx context.Context, sessionID string) ([]store.PromptSubmission, error) {
	if f.broken {
		return nil, errors.New("queued list unreadable")
	}
	return f.SubmissionRepository.ListQueuedUserPromptSubmissions(ctx, sessionID)
}

// When Stop stores a pause and the list read right after fails, the prompt
// still waits until the person resumes, both in the same process and after a
// restart.
func TestStopKeepsPauseWhenListReadFails(t *testing.T) {
	for _, restart := range []bool{false, true} {
		name := "same process"
		if restart {
			name = "after restart"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			repos := storetest.New(t, testdbseed.DefaultProjectID)
			listed := &failingQueuedList{SubmissionRepository: repos.Submissions}
			repos.Submissions = listed
			mgr := newTestManagerWithStore(t, repos)
			sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			testdbseed.BindSessionWorkspace(t, repos.DB(), sess.ID, t.TempDir())

			// Read the queue hold as not paused before the prompt starts.
			_, err = mgr.Chats.Drafts.SetHold(ctx, sess.ID, 0, false)
			testutil.FailErr(t, "read queue as unpaused", err)

			row, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), "Read main.go.", promptinput.Input{TurnKind: turnkind.User, Text: "Read main.go."})
			testutil.FailErr(t, "admit the prompt", err)
			testutil.FailErr(t, "place the draft", mgr.Submissions.RouteDraft(ctx, row, "Read main.go."))

			// Take the prompt out of the draft to start, before its turn opens.
			_, ok, err := mgr.RewindRuntime.Queue.TakeNextTurn(sess.ID, func(items []api.QueueItem) error {
				_, claimed, claimErr := repos.Submissions.ClaimPromptSubmissions(ctx, []string{items[0].ID})
				if claimErr != nil {
					return claimErr
				}
				if !claimed {
					return errors.New("prompt not claimed")
				}
				return nil
			})
			testutil.FailErr(t, "take prompt to start", err)
			if !ok {
				t.Fatal("queued prompt was not taken")
			}

			// Fail the list read right after ReturnStoppedPromptSubmissions stores the pause.
			listed.broken = true
			if err := mgr.Stops.Abort(ctx, sess.ID, "user stopped"); err == nil {
				t.Fatal("stop succeeded despite failing queued list read")
			}
			listed.broken = false

			if restart {
				mgr = newTestManagerWithStore(t, repos)
				_, err = mgr.Submissions.RecoverPromptSubmissions(ctx)
				testutil.FailErr(t, "recover prompts after restart", err)
			}

			testutil.FailErr(t, "drain while paused", mgr.Submissions.DrainPromptSubmissions(ctx, sess.ID))
			if asked := userTexts(t, repos, sess.ID); len(asked) != 0 {
				t.Fatalf("stopped prompt ran before resume: %q", asked)
			}
			draft := mgr.Chats.Drafts.Snapshot(sess.ID)
			if !draft.Hold || len(draft.QueueItems) != 1 {
				t.Fatalf("draft after stop = %+v, want held with 1 prompt", draft)
			}

			_, err = mgr.Chats.Drafts.SetHold(ctx, sess.ID, draft.Revision, false)
			testutil.FailErr(t, "resume the queue", err)
			testutil.FailErr(t, "drain after resume", mgr.Submissions.DrainPromptSubmissions(ctx, sess.ID))
			if asked := userTexts(t, repos, sess.ID); !slices.Equal(asked, []string{"Read main.go."}) {
				t.Fatalf("asked after resume = %q, want stopped prompt once", asked)
			}
		})
	}
}

// While a turn runs, Send marks Continuation on the prompt and releases the
// pause in one transaction: if either write fails, both pause and prompt stay
// as before.
func TestFailedSendLeavesPauseAndContinuationUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name    string
		trigger string
	}{
		{
			name: "prompt update fails",
			trigger: `CREATE TRIGGER fail_prompt_update BEFORE UPDATE ON prompt_submissions
				BEGIN SELECT RAISE(ABORT, 'inject prompt update failure'); END`,
		},
		{
			name: "hold release fails",
			trigger: `CREATE TRIGGER fail_hold_release BEFORE DELETE ON queue_holds
				BEGIN SELECT RAISE(ABORT, 'inject hold release failure'); END`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			mgr, repos := newTestManager(t)
			sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			testdbseed.BindSessionWorkspace(t, repos.DB(), sess.ID, t.TempDir())
			testutil.FailErr(t, "mark session busy", repos.Sessions.SetSessionStatus(ctx, sess.ID, api.SessionStatusBusy))

			row, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), "Follow up.", promptinput.Input{TurnKind: turnkind.User, Text: "Follow up."})
			testutil.FailErr(t, "admit the prompt", err)
			testutil.FailErr(t, "place the draft", mgr.Submissions.RouteDraft(ctx, row, "Follow up."))
			draft, err := mgr.Chats.Drafts.SetHold(ctx, sess.ID, mgr.Chats.Drafts.Snapshot(sess.ID).Revision, true)
			testutil.FailErr(t, "pause the queue", err)

			_, err = repos.DB().ExecContext(ctx, tc.trigger)
			testutil.FailErr(t, "install failure trigger", err)

			if _, err := mgr.Chats.Drafts.Send(ctx, sess.ID, draft.Revision); err == nil {
				t.Fatalf("Send succeeded despite %s", tc.name)
			}

			held, err := repos.Submissions.QueueHold(ctx, sess.ID)
			testutil.FailErr(t, "read stored hold", err)
			if !held.Held() {
				t.Fatal("failed Send released stored pause")
			}
			after := mgr.Chats.Drafts.Snapshot(sess.ID)
			if !after.Hold || after.Sending || after.Revision != draft.Revision {
				t.Fatalf("failed Send changed in-memory draft: got %+v, want %+v", after, draft)
			}
			stored, err := repos.Submissions.GetPromptSubmission(ctx, row.ID)
			testutil.FailErr(t, "read stored prompt", err)
			in, err := promptinput.FromSubmission(stored)
			testutil.FailErr(t, "decode stored prompt", err)
			if in.Continuation {
				t.Fatal("failed Send left Continuation mark on prompt")
			}
		})
	}
}

// Arranging is stored beside the pause in queue_holds: if the host restarts
// while arranging (even for a chat no client has open), no turn starts until
// the hold is ended, while an explicit pause made before arranging stays paused
// when arranging ends.
func TestArrangeHoldSurvivesRestartAndPreservesPause(t *testing.T) {
	for _, paused := range []bool{false, true} {
		t.Run(fmt.Sprintf("paused=%v", paused), func(t *testing.T) {
			ctx := t.Context()
			mgr, repos := newTestManager(t)
			sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			testdbseed.BindSessionWorkspace(t, repos.DB(), sess.ID, t.TempDir())

			row, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), "Read main.go.", promptinput.Input{TurnKind: turnkind.User, Text: "Read main.go."})
			testutil.FailErr(t, "admit the prompt", err)
			testutil.FailErr(t, "place the draft", mgr.Submissions.RouteDraft(ctx, row, "Read main.go."))
			_, err = mgr.Chats.Drafts.SetHold(ctx, sess.ID, mgr.Chats.Drafts.Snapshot(sess.ID).Revision, paused)
			testutil.FailErr(t, "set initial pause", err)

			draft, err := mgr.Chats.Drafts.SetTransientHold(ctx, sess.ID, "window:a", true)
			testutil.FailErr(t, "begin arrange hold for window:a", err)
			if !draft.Hold || !slices.Equal(draft.ArrangingClients, []string{"window:a"}) {
				t.Fatalf("arrange hold = %+v, want Hold=true ArrangingClients=[window:a]", draft)
			}

			// A second window joins and then releases its own hold: window:a's hold must remain
			// and an immediate drain must start nothing.
			_, err = mgr.Chats.Drafts.SetTransientHold(ctx, sess.ID, "window:b", true)
			testutil.FailErr(t, "begin arrange hold for window:b", err)
			draft, err = mgr.Chats.Drafts.SetTransientHold(ctx, sess.ID, "window:b", false)
			testutil.FailErr(t, "end arrange hold for window:b", err)
			if !draft.Hold || !slices.Equal(draft.ArrangingClients, []string{"window:a"}) {
				t.Fatalf("after window:b release = %+v, want Hold=true ArrangingClients=[window:a]", draft)
			}
			testutil.FailErr(t, "drain after window:b release", mgr.Submissions.DrainPromptSubmissions(ctx, sess.ID))
			if asked := userTexts(t, repos, sess.ID); len(asked) != 0 {
				t.Fatalf("prompt ran after window:b released while window:a still held: %q", asked)
			}

			// Edit the waiting message before the host restarts.
			_, err = mgr.Chats.Drafts.UpdateText(ctx, sess.ID, draft.Revision, row.ID, "Read main.go carefully.")
			testutil.FailErr(t, "update queued prompt text", err)

			// While arranging in the same process, nothing drains either way.
			testutil.FailErr(t, "drain while arranging", mgr.Submissions.DrainPromptSubmissions(ctx, sess.ID))
			if asked := userTexts(t, repos, sess.ID); len(asked) != 0 {
				t.Fatalf("prompt ran while arranging: %q", asked)
			}

			// Restart without endArrange (simulating both open and unopened chats).
			after := newTestManagerWithStore(t, repos)
			_, err = after.Submissions.RecoverPromptSubmissions(ctx)
			testutil.FailErr(t, "recover prompts after restart", err)
			testutil.FailErr(t, "drain after restart", after.Submissions.DrainPromptSubmissions(ctx, sess.ID))

			if asked := userTexts(t, repos, sess.ID); len(asked) != 0 {
				t.Fatalf("prompt ran after restart while arranging hold persisted: %q", asked)
			}
			afterDraft := after.Chats.Drafts.Snapshot(sess.ID)
			if !afterDraft.Hold || !slices.Equal(afterDraft.ArrangingClients, []string{"window:a"}) || len(afterDraft.QueueItems) != 1 {
				t.Fatalf("draft after restart = %+v, want Hold=true ArrangingClients=[window:a] with 1 item", afterDraft)
			}

			// End window:a's arranging hold after restart.
			released, err := after.Chats.Drafts.SetTransientHold(ctx, sess.ID, "window:a", false)
			testutil.FailErr(t, "end arrange hold after restart", err)
			testutil.FailErr(t, "drain after ending arrange hold", after.Submissions.DrainPromptSubmissions(ctx, sess.ID))

			if !paused {
				if released.Hold || len(released.ArrangingClients) != 0 {
					t.Fatalf("draft after ending arrange hold = %+v, want unheld", released)
				}
				if asked := userTexts(t, repos, sess.ID); !slices.Equal(asked, []string{"Read main.go carefully."}) {
					t.Fatalf("prompt after ending arrange hold = %q, want last saved text", asked)
				}
				return
			}
			if !released.Hold || len(released.ArrangingClients) != 0 {
				t.Fatalf("paused draft after ending arrange hold = %+v, want Hold=true ArrangingClients=[]", released)
			}
			if asked := userTexts(t, repos, sess.ID); len(asked) != 0 {
				t.Fatalf("explicitly paused prompt ran after ending arrange hold: %q", asked)
			}
			// Explicit resume clears the remaining pause and runs the last saved message.
			_, err = after.Chats.Drafts.SetHold(ctx, sess.ID, released.Revision, false)
			testutil.FailErr(t, "resume paused queue after restart", err)
			testutil.FailErr(t, "drain after resume", after.Submissions.DrainPromptSubmissions(ctx, sess.ID))
			if asked := userTexts(t, repos, sess.ID); !slices.Equal(asked, []string{"Read main.go carefully."}) {
				t.Fatalf("prompt after resume = %q, want last saved text", asked)
			}
		})
	}
}

// Removing the last waiting prompt releases the stored pause in the same
// transaction, so after a restart the next prompt sent runs instead of waiting.
func TestRemovingLastQueuedPromptReleasesPauseAcrossRestart(t *testing.T) {
	ctx := t.Context()
	mgr, repos := newTestManager(t)
	sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testdbseed.BindSessionWorkspace(t, repos.DB(), sess.ID, t.TempDir())

	first, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), "First.", promptinput.Input{TurnKind: turnkind.User, Text: "First."})
	testutil.FailErr(t, "admit first", err)
	testutil.FailErr(t, "route first", mgr.Submissions.RouteDraft(ctx, first, "First."))
	second, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), "Second.", promptinput.Input{TurnKind: turnkind.User, Text: "Second."})
	testutil.FailErr(t, "admit second", err)
	testutil.FailErr(t, "route second", mgr.Submissions.RouteDraft(ctx, second, "Second."))

	draft, err := mgr.Chats.Drafts.SetHold(ctx, sess.ID, mgr.Chats.Drafts.Snapshot(sess.ID).Revision, true)
	testutil.FailErr(t, "pause queue", err)

	// Removing one of two items keeps the pause.
	draft, err = mgr.Chats.Drafts.Remove(ctx, sess.ID, draft.Revision, []string{first.ID})
	testutil.FailErr(t, "remove first prompt", err)
	if !draft.Hold {
		t.Fatal("removing one of two prompts cleared the pause")
	}
	held, err := repos.Submissions.QueueHold(ctx, sess.ID)
	testutil.FailErr(t, "check stored hold after partial remove", err)
	if !held.Held() {
		t.Fatal("stored hold cleared while a prompt still waited")
	}

	// Removing the last item releases the stored pause in the same transaction.
	draft, err = mgr.Chats.Drafts.Remove(ctx, sess.ID, draft.Revision, []string{second.ID})
	testutil.FailErr(t, "remove last prompt", err)
	if draft.Hold || len(draft.QueueItems) != 0 {
		t.Fatalf("draft after emptying = %+v, want empty and unheld", draft)
	}
	held, err = repos.Submissions.QueueHold(ctx, sess.ID)
	testutil.FailErr(t, "check stored hold after emptying", err)
	if held.Held() {
		t.Fatal("stored hold survived removing the last waiting prompt")
	}

	// Restart, then send a new prompt: it runs immediately.
	after := newTestManagerWithStore(t, repos)
	_, err = after.Submissions.RecoverPromptSubmissions(ctx)
	testutil.FailErr(t, "recover after restart", err)
	third, _, err := after.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), "Third.", promptinput.Input{TurnKind: turnkind.User, Text: "Third."})
	testutil.FailErr(t, "admit third", err)
	testutil.FailErr(t, "drain third", after.Submissions.DrainPromptSubmissions(ctx, sess.ID))
	_ = third
	if asked := userTexts(t, repos, sess.ID); !slices.Equal(asked, []string{"Third."}) {
		t.Fatalf("asked after restart = %q, want [\"Third.\"]", asked)
	}
}

type hookQueuedList struct {
	store.SubmissionRepository
	onList func(ctx context.Context, sessionID string)
}

func (h *hookQueuedList) ListQueuedUserPromptSubmissions(ctx context.Context, sessionID string) ([]store.PromptSubmission, error) {
	if h.onList != nil {
		fn := h.onList
		h.onList = nil
		fn(ctx, sessionID)
	}
	return h.SubmissionRepository.ListQueuedUserPromptSubmissions(ctx, sessionID)
}

// If the person ends the pause between Stop storing it and TakeBack running,
// TakeBack reads the current stored hold under the lock and does not put the
// ended pause back in memory.
func TestStopDoesNotRestorePauseEndedBeforeTakeBack(t *testing.T) {
	ctx := t.Context()
	repos := storetest.New(t, testdbseed.DefaultProjectID)
	hooked := &hookQueuedList{SubmissionRepository: repos.Submissions}
	repos.Submissions = hooked
	mgr := newTestManagerWithStore(t, repos)
	sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testdbseed.BindSessionWorkspace(t, repos.DB(), sess.ID, t.TempDir())

	row, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), "Read main.go.", promptinput.Input{TurnKind: turnkind.User, Text: "Read main.go."})
	testutil.FailErr(t, "admit the prompt", err)
	testutil.FailErr(t, "place the draft", mgr.Submissions.RouteDraft(ctx, row, "Read main.go."))

	_, ok, err := mgr.RewindRuntime.Queue.TakeNextTurn(sess.ID, func(items []api.QueueItem) error {
		_, claimed, claimErr := repos.Submissions.ClaimPromptSubmissions(ctx, []string{items[0].ID})
		if claimErr != nil {
			return claimErr
		}
		if !claimed {
			return errors.New("prompt not claimed")
		}
		return nil
	})
	testutil.FailErr(t, "take prompt to start", err)
	if !ok {
		t.Fatal("queued prompt was not taken")
	}

	// Between ReturnStoppedPromptSubmissions storing the pause and TakeBack
	// running, the person ends the pause.
	hooked.onList = func(ctx context.Context, sessionID string) {
		rev := mgr.Chats.Drafts.Snapshot(sessionID).Revision
		_, setErr := mgr.Chats.Drafts.SetHold(ctx, sessionID, rev, false)
		testutil.FailErr(t, "end pause between stop steps", setErr)
	}

	testutil.FailErr(t, "stop session", mgr.Stops.Abort(ctx, sess.ID, "user stopped"))

	if draft := mgr.Chats.Drafts.Snapshot(sess.ID); draft.Hold {
		t.Fatalf("TakeBack restored ended pause in memory: %+v", draft)
	}
	held, err := repos.Submissions.QueueHold(ctx, sess.ID)
	testutil.FailErr(t, "read stored hold", err)
	if held.Held() {
		t.Fatal("stored hold unexpectedly true after person ended it")
	}
}

// If Stop returns prompt A and stores the pause, then listing fails so only
// prompt B is shown in memory, removing B must not end the pause because A
// still waits on disk.
func TestRemovingLastVisiblePromptKeepsPauseWhenAnotherWaitsOnDisk(t *testing.T) {
	ctx := t.Context()
	repos := storetest.New(t, testdbseed.DefaultProjectID)
	listed := &failingQueuedList{SubmissionRepository: repos.Submissions}
	repos.Submissions = listed
	mgr := newTestManagerWithStore(t, repos)
	sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testdbseed.BindSessionWorkspace(t, repos.DB(), sess.ID, t.TempDir())

	promptA, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), "Prompt A.", promptinput.Input{TurnKind: turnkind.User, Text: "Prompt A."})
	testutil.FailErr(t, "admit A", err)
	testutil.FailErr(t, "route A", mgr.Submissions.RouteDraft(ctx, promptA, "Prompt A."))
	promptB, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), "Prompt B.", promptinput.Input{TurnKind: turnkind.User, Text: "Prompt B."})
	testutil.FailErr(t, "admit B", err)
	testutil.FailErr(t, "route B", mgr.Submissions.RouteDraft(ctx, promptB, "Prompt B."))

	// Claim A to start before its turn opens; only B remains in memory.
	_, ok, err := mgr.RewindRuntime.Queue.TakeNextTurn(sess.ID, func(items []api.QueueItem) error {
		_, claimed, claimErr := repos.Submissions.ClaimPromptSubmissions(ctx, []string{items[0].ID})
		if claimErr != nil {
			return claimErr
		}
		if !claimed {
			return errors.New("prompt A not claimed")
		}
		return nil
	})
	testutil.FailErr(t, "take A to start", err)
	if !ok {
		t.Fatal("prompt A was not taken")
	}

	// Stop returns A and stores the pause, then the list read fails so only B
	// stays visible in the draft.
	listed.broken = true
	if err := mgr.Stops.Abort(ctx, sess.ID, "user stopped"); err == nil {
		t.Fatal("stop succeeded despite failing queued list read")
	}
	listed.broken = false

	// Removing B empties the in-memory draft, but A still waits in the store.
	before := mgr.Chats.Drafts.Snapshot(sess.ID)
	afterRemove, err := mgr.Chats.Drafts.Remove(ctx, sess.ID, before.Revision, []string{promptB.ID})
	testutil.FailErr(t, "remove B", err)
	if !afterRemove.Hold {
		t.Fatalf("removing B cleared hold while A still waited: %+v", afterRemove)
	}
	held, err := repos.Submissions.QueueHold(ctx, sess.ID)
	testutil.FailErr(t, "read stored hold after removing B", err)
	if !held.Held() {
		t.Fatal("stored hold cleared while A still waited on disk")
	}

	// After a restart, A must still wait until the person resumes.
	after := newTestManagerWithStore(t, repos)
	_, err = after.Submissions.RecoverPromptSubmissions(ctx)
	testutil.FailErr(t, "recover after restart", err)
	testutil.FailErr(t, "drain after restart", after.Submissions.DrainPromptSubmissions(ctx, sess.ID))
	if asked := userTexts(t, repos, sess.ID); len(asked) != 0 {
		t.Fatalf("prompt A ran after restart without resume: %q", asked)
	}
	draft := after.Chats.Drafts.Snapshot(sess.ID)
	if !draft.Hold || len(draft.QueueItems) != 1 || draft.QueueItems[0].ID != promptA.ID {
		t.Fatalf("draft after restart = %+v, want held with prompt A", draft)
	}

	_, err = after.Chats.Drafts.SetHold(ctx, sess.ID, draft.Revision, false)
	testutil.FailErr(t, "resume after restart", err)
	testutil.FailErr(t, "drain after resume", after.Submissions.DrainPromptSubmissions(ctx, sess.ID))
	if asked := userTexts(t, repos, sess.ID); !slices.Equal(asked, []string{"Prompt A."}) {
		t.Fatalf("asked after resume = %q, want [\"Prompt A.\"]", asked)
	}
}
