package promptsource

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/batchcontrol"
	"github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/promptstate"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/submissions"
	"github.com/lycaon/lycaon/internal/session/submissionstate"
	"github.com/lycaon/lycaon/internal/session/turnadmission"
	"github.com/lycaon/lycaon/internal/session/turnclock"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/session/turnsettlement"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Every published lease edge reaches the turn clock, including when no event
// publisher is attached.
func TestPublishedWaitLeaseEdgesDriveTheTurnClock(t *testing.T) {
	sessionID := uuid.NewString()
	t.Cleanup(func() { progress.ForgetClock(sessionID) })
	clocks := turnclock.New(testutil.StandaloneChats{}, nil)
	loop := &Loop{Clocks: clocks}
	lease := loopwake.WaitLease{ActivityID: uuid.NewString(), SessionID: sessionID, Active: true}

	for _, active := range []bool{true, true, false} {
		lease.Active = active
		loop.PublishWaitLease(t.Context(), sessionID, lease)
		if !progress.Clock(sessionID).Running() {
			t.Fatalf("after the active=%v edge the clock stopped while the host owes the turn a wait", active)
		}
	}
	clocks.Begin(t.Context(), sessionID, false)()
	if progress.Clock(sessionID).Running() {
		t.Fatal("the successor run's end left the released wait counting")
	}
}

func TestLoopRunPromptResumesStoredReceipt(t *testing.T) {
	st := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	inputRaw, err := json.Marshal(promptinput.Input{
		TurnKind:   turnkind.HostSignal,
		Text:       "resume stored wake",
		HostSignal: &promptinput.HostSignal{Kind: api.MessageKindHostKick, ID: string(anchor.WaitTimerFired)},
	})
	testutil.FailErr(t, "marshal host receipt input", err)

	row, _, err := st.Submissions.PutPromptSubmission(t.Context(), store.PromptSubmission{
		ID:          uuid.NewString(),
		SessionID:   sess.ID,
		ProjectID:   sess.ProjectID,
		InputDigest: "resume-digest",
		InputJSON:   string(inputRaw),
		Origin:      store.PromptSubmissionOriginLoopWake,
	})
	testutil.FailErr(t, "store host receipt", err)

	subState := submissionstate.New(st.Sessions, st.Transcript, st.Submissions, nil)
	var executed atomic.Int32
	svc := submissions.New(
		st.Sessions,
		st.Submissions,
		st.People,
		nil,
		lifecycle.New(st.Sessions),
		nil,
		nil,
		nil,
		subState,
		&promptstate.MutexRegistry{},
		func(ctx context.Context, _ lifecycle.Turn, sessionID string, _ promptinput.Input, lock *promptstate.Lock) (*promptresult.Result, error) {
			defer lock.Unlock()
			subState.MarkTurnBegan(ctx)
			if sessionID != sess.ID {
				return nil, errors.New("unexpected session ID")
			}
			executed.Add(1)
			return &promptresult.Result{MessageID: "msg-resumed"}, nil
		},
		nil,
		nil,
		nil,
	)

	deps := (&Loop{Submissions: svc}).Build()
	res, err := deps.RunPrompt(t.Context(), loopwake.HostWakeActionableInput{
		SessionID: sess.ID,
		ReceiptID: row.ID,
	})
	testutil.FailErr(t, "resume stored host receipt", err)
	if executed.Load() != 1 {
		t.Fatalf("executed = %d, want 1", executed.Load())
	}
	if res == nil || res.MessageID != "msg-resumed" {
		t.Fatalf("result = %+v, want MessageID msg-resumed", res)
	}

	missingID := uuid.NewString()
	_, err = deps.RunPrompt(t.Context(), loopwake.HostWakeActionableInput{
		SessionID: sess.ID,
		ReceiptID: missingID,
	})
	var unbegun *loopwake.UnbegunTurnError
	if !errors.As(err, &unbegun) || unbegun.ReceiptID != missingID {
		t.Fatalf("missing receipt err = %v, want UnbegunTurnError for receipt %s", err, missingID)
	}
}

type faultRetryStoppedTurns struct {
	execution.Turns
	err error
}

func (s faultRetryStoppedTurns) LatestCompletedTurnOutcome(context.Context, string) (string, time.Time, error) {
	return "", time.Time{}, s.err
}

func TestLoopRunPromptWrapsRetryStoppedLookupErrorAsUnbegunTurn(t *testing.T) {
	st := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	readErr := errors.New("turn history unavailable")
	var dispatched atomic.Int32
	svc := submissions.New(
		st.Sessions,
		st.Submissions,
		st.People,
		nil,
		nil,
		nil,
		nil,
		nil,
		submissionstate.New(st.Sessions, st.Transcript, st.Submissions, nil),
		&promptstate.MutexRegistry{},
		func(_ context.Context, _ lifecycle.Turn, _ string, _ promptinput.Input, lock *promptstate.Lock) (*promptresult.Result, error) {
			lock.Unlock()
			dispatched.Add(1)
			return &promptresult.Result{}, nil
		},
		nil,
		nil,
		nil,
	)

	deps := (&Loop{
		Submissions: svc,
		Turns:       execution.NewJournal(faultRetryStoppedTurns{Turns: st.Turns, err: readErr}),
	}).Build()

	_, err = deps.RunPrompt(t.Context(), loopwake.HostWakeActionableInput{
		SessionID: sess.ID,
		Wake:      anchor.WaitTimerFired,
	})
	var unbegun *loopwake.UnbegunTurnError
	if !errors.As(err, &unbegun) || !errors.Is(err, readErr) {
		t.Fatalf("RunPrompt err = %v, want UnbegunTurnError wrapping %v", err, readErr)
	}
	if dispatched.Load() != 0 {
		t.Fatalf("dispatched = %d, want 0 when retry-stop lookup fails", dispatched.Load())
	}
}

type faultGetMessageTranscript struct {
	Transcript
	err error
}

func (f faultGetMessageTranscript) GetMessage(context.Context, string, string) (api.Message, error) {
	return api.Message{}, f.err
}

func TestLoopHasMessageDistinguishesPresentMissingAndReadError(t *testing.T) {
	st := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "append message", st.Transcript.AppendMessages(t.Context(), sess.ID, api.Message{
		ID:      "msg-present",
		Role:    api.MessageRoleUser,
		Content: "hello",
	}))

	deps := (&Loop{TranscriptStore: st.Transcript}).Build()

	ok, err := deps.HasMessage(t.Context(), sess.ID, "msg-present")
	testutil.FailErr(t, "lookup present message", err)
	if !ok {
		t.Fatal("HasMessage returned false for a stored message")
	}

	ok, err = deps.HasMessage(t.Context(), sess.ID, "msg-missing")
	testutil.FailErr(t, "lookup missing message", err)
	if ok {
		t.Fatal("HasMessage returned true for a missing message")
	}

	readErr := errors.New("transcript store unavailable")
	faultDeps := (&Loop{TranscriptStore: faultGetMessageTranscript{Transcript: st.Transcript, err: readErr}}).Build()
	ok, err = faultDeps.HasMessage(t.Context(), sess.ID, "msg-present")
	if ok || !errors.Is(err, readErr) {
		t.Fatalf("faulted HasMessage = (%v, %v), want (false, %v)", ok, err, readErr)
	}
}

func TestLoopWorkerNameResolvesHandlesUnsetAndPropagatesErrors(t *testing.T) {
	unsetDeps := (&Loop{}).Build()
	name, err := unsetDeps.WorkerName(t.Context(), "job-1")
	testutil.FailErr(t, "unset WorkerName", err)
	if name != "" {
		t.Fatalf("unset WorkerName = %q, want empty", name)
	}

	readErr := errors.New("worker table unreadable")
	deps := (&Loop{
		WorkerNames: func(_ context.Context, jobID string) (string, bool, error) {
			if jobID == "job-ok" {
				return "researcher", true, nil
			}
			return "", false, readErr
		},
	}).Build()

	name, err = deps.WorkerName(t.Context(), "job-ok")
	testutil.FailErr(t, "resolve worker name", err)
	if name != "researcher" {
		t.Fatalf("WorkerName(job-ok) = %q, want researcher", name)
	}

	name, err = deps.WorkerName(t.Context(), "job-err")
	if name != "" || !errors.Is(err, readErr) {
		t.Fatalf("WorkerName(job-err) = (%q, %v), want (\"\", %v)", name, err, readErr)
	}
}

type overlayTestLedger struct {
	tasks []api.WorkerTask
}

func (l overlayTestLedger) ListBySession(_ context.Context, projectID, parentID string, statuses ...api.WorkerStatus) ([]api.WorkerTask, error) {
	var out []api.WorkerTask
	for _, task := range l.tasks {
		if task.ProjectID != projectID || task.ParentSessionID != parentID {
			continue
		}
		if len(statuses) > 0 && !slices.Contains(statuses, task.Status) {
			continue
		}
		out = append(out, task)
	}
	return out, nil
}

func (l overlayTestLedger) ListPendingOutcomes(context.Context) ([]api.WorkerTask, error) {
	return nil, nil
}

func (l overlayTestLedger) Get(id string) (*api.WorkerTask, bool) {
	for i := range l.tasks {
		if l.tasks[i].ID == id {
			copied := l.tasks[i]
			return &copied, true
		}
	}
	return nil, false
}

func (l overlayTestLedger) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	task, ok := l.Get(id)
	return task, ok, nil
}

func (l overlayTestLedger) ListPendingOutcomesForParent(_ context.Context, _, parentSessionID string) ([]api.WorkerTask, error) {
	var out []api.WorkerTask
	for _, task := range l.tasks {
		if task.ParentSessionID == parentSessionID {
			out = append(out, task)
		}
	}
	return out, nil
}

func (l overlayTestLedger) ListPendingOverlaysForParent(_ context.Context, _, parentSessionID string) ([]api.WorkerTask, error) {
	var out []api.WorkerTask
	for _, task := range l.tasks {
		if task.ParentSessionID == parentSessionID && task.MergeStatus == api.WorkerMergeStatusPending {
			out = append(out, task)
		}
	}
	return out, nil
}

func (l overlayTestLedger) ParentGeneration(context.Context, string) (int64, error) {
	return 1, nil
}

func TestLoopHostWakeOverlayPromoteDueReflectsSessionAndOverlayState(t *testing.T) {
	st := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	ledger := &overlayTestLedger{}
	state := workeroutcomes.NewState(workeroutcomes.StatePorts{
		Workers:         ledger,
		SessionStore:    st.Sessions,
		TranscriptStore: st.Transcript,
	})
	deps := (&Loop{SessionStore: st.Sessions, State: state}).Build()

	due, err := deps.HostWakeOverlayPromoteDue(t.Context(), uuid.NewString())
	testutil.FailErr(t, "missing session overlay promote check", err)
	if due {
		t.Fatal("missing session reported overlay promote due")
	}

	due, err = deps.HostWakeOverlayPromoteDue(t.Context(), sess.ID)
	testutil.FailErr(t, "empty overlay promote check", err)
	if due {
		t.Fatal("session without pending overlays reported overlay promote due")
	}

	ledger.tasks = []api.WorkerTask{{
		ID:              "job-overlay-1",
		ProjectID:       sess.ProjectID,
		ParentSessionID: sess.ID,
		Status:          api.WorkerStatusComplete,
		Scope:           &api.TaskScope{Mode: api.TaskScopeModeWrite},
		WorkspaceRoot:   t.TempDir(),
		MergeStatus:     api.WorkerMergeStatusPending,
	}}
	due, err = deps.HostWakeOverlayPromoteDue(t.Context(), sess.ID)
	testutil.FailErr(t, "pending overlay promote check", err)
	if !due {
		t.Fatal("session with pending write overlay did not report overlay promote due")
	}

	readErr := errors.New("session store unavailable")
	faultSessions := &toggleFaultSessions{Sessions: st.Sessions, err: readErr}
	faultSessions.fail.Store(true)
	due, err = (&Loop{SessionStore: faultSessions, State: state}).Build().HostWakeOverlayPromoteDue(t.Context(), sess.ID)
	if due || !errors.Is(err, readErr) {
		t.Fatalf("faulted session lookup = (%v, %v), want (false, %v)", due, err, readErr)
	}

	due, err = (&Loop{SessionStore: st.Sessions}).Build().HostWakeOverlayPromoteDue(t.Context(), sess.ID)
	var unknown *workeroutcomes.ReadUnknownError
	if due || !errors.As(err, &unknown) {
		t.Fatalf("unreadable worker state = (%v, %v), want (false, *workeroutcomes.ReadUnknownError)", due, err)
	}
}

type faultSetStatusSessions struct {
	store.SessionRepository
	err error
}

func (f faultSetStatusSessions) SetSessionStatus(context.Context, string, api.SessionStatus) error {
	return f.err
}

type countingQueuedSubmissions struct {
	store.SubmissionRepository
	listed atomic.Int32
}

func (c *countingQueuedSubmissions) ListQueuedUserPromptSubmissions(ctx context.Context, sessionID string) ([]store.PromptSubmission, error) {
	c.listed.Add(1)
	return c.SubmissionRepository.ListQueuedUserPromptSubmissions(ctx, sessionID)
}

func TestLoopOnStateNeedsRepairStillEndsAdmissionRoundWhenSettlementFails(t *testing.T) {
	st := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	faultSessions := faultSetStatusSessions{
		SessionRepository: st.Sessions,
		err:               errors.New("session status write failed"),
	}
	status := execution.NewStatus(st.Sessions, st.Transcript)
	settlement := turnsettlement.New(faultSessions, stubSettlementGate{}, &promptstate.MutexRegistry{}, status, nil, &batchcontrol.Service{})
	settlement.Clocks = turnclock.New(st.Sessions, st.Turns)

	queuedSubs := &countingQueuedSubmissions{SubmissionRepository: st.Submissions}
	admission := turnadmission.New(st.Sessions, queuedSubs, &lifecycle.State{}, nil, nil, nil)

	deps := (&Loop{
		Settlement: settlement,
		Admission:  admission,
	}).Build()
	deps.OnStateNeedsRepair(t.Context(), sess.ID, errors.New("worker state unreadable"))

	if queuedSubs.listed.Load() != 1 {
		t.Fatalf("RoundEnd queued-submission checks = %d, want 1 even when settlement fails", queuedSubs.listed.Load())
	}
}
