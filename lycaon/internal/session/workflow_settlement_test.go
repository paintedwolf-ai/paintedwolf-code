package session

import (
	"context"
	"errors"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

type settlementWorkflowSource struct {
	active *api.WorkflowRun
	err    error
}

func (s *settlementWorkflowSource) ActiveBySession(context.Context, string) (*api.WorkflowRun, error) {
	return s.active, s.err
}
func (*settlementWorkflowSource) GetScaffoldVars(context.Context, string) (map[string]any, error) {
	return nil, nil
}
func (*settlementWorkflowSource) HumanApprovalAwaiting(context.Context, string) (bool, error) {
	return false, nil
}
func (*settlementWorkflowSource) HostObligationHeld(context.Context, string) (bool, error) {
	return false, nil
}
func (*settlementWorkflowSource) HostObligationHoldKinds(context.Context, string) []string {
	return nil
}

type settlementWorkerQueue struct {
	idle atomic.Bool
}

func (q *settlementWorkerQueue) ListBySession(_ context.Context, projectID, sessionID string, _ ...api.WorkerStatus) ([]api.WorkerTask, error) {
	if q.idle.Load() {
		return nil, nil
	}
	return []api.WorkerTask{{ID: "waiting-worker", ProjectID: projectID, ParentSessionID: sessionID, Status: api.WorkerStatusRunning}}, nil
}
func (*settlementWorkerQueue) ListPendingOutcomes(context.Context) ([]api.WorkerTask, error) {
	return nil, nil
}
func (q *settlementWorkerQueue) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	task, found := q.Get(id)
	return task, found, nil
}

func (*settlementWorkerQueue) Get(string) (*api.WorkerTask, bool) { return nil, false }

func TestWorkflowCompletionSettlesAfterExecutionDrains(t *testing.T) {
	for _, blocker := range []string{"none", "execution", "workers", "session lock"} {
		t.Run(blocker, func(t *testing.T) {
			ctx := t.Context()
			st := storetest.New(t, testdbseed.DefaultProjectID)
			mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
			loopWorkflowFixture1 := &settlementWorkflowSource{}
			mgr.SetLoopWorkflowSource(&loopwake.WorkflowDomains{Runs: loopWorkflowFixture1, Approvals: loopWorkflowFixture1, Obligations: loopWorkflowFixture1})
			sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			testutil.FailErr(t, "mark busy", st.Sessions.SetSessionStatus(ctx, sess.ID, api.SessionStatusBusy))
			hub := events.NewMemoryHub()
			mgr.SetEventPublisher(&events.Publisher{Hub: hub})
			eventCh, unsubscribe, err := hub.Subscribe(ctx, events.Subscription{Project: sess.ProjectID, Viewer: testutil.HostOwner()})
			testutil.FailErr(t, "subscribe", err)
			t.Cleanup(unsubscribe)
			loop := mgr.Coordinator.Runtime.CoordinatorLoop()
			workers := &settlementWorkerQueue{}
			workers.idle.Store(blocker != "workers")
			mgr.SetWorkerQueue(workers, nil)
			loop.Waits.EnterSleep(ctx, sess.ID, time.Now().Add(time.Hour), "phase wait", loopwake.HostObligationWaitTriggers(false), nil, loopwake.SleepMoverHost, loopwake.SleepHoldExplicitWait)
			unblock := func() {}
			switch blocker {
			case "execution":
				unblock = loop.Admission.BeginPromptExecution(ctx, sess.ID)
			case "workers":
				unblock = func() { workers.idle.Store(true) }
			case "session lock":
				lock := mgr.Runner.Execution.Prompt.Acquire(sess.ID)
				lock.Lock()
				unblock = lock.Unlock
			}
			testutil.FailErr(t, "notify workflow completion", mgr.Runner.Settlement.CompleteWorkflow(ctx, sess.ID, "finished-run"))
			if blocker != "none" {
				current, err := st.Sessions.Get(ctx, sess.ID)
				testutil.FailErr(t, "read held session", err)
				if current.Status != api.SessionStatusBusy {
					t.Fatalf("settled while %s remained", blocker)
				}
				assertNoSessionIdleEvent(t, eventCh)
			}
			unblock()
			testutil.FailErr(t, "settle after drain", mgr.Runner.Settlement.SettlePending(ctx, sess.ID))
			if disposition := awaitIdleDisposition(t, eventCh); disposition != api.SessionIdleDispositionCompleted {
				t.Fatalf("disposition=%q", disposition)
			}
			current, err := st.Sessions.Get(ctx, sess.ID)
			testutil.FailErr(t, "read settled session", err)
			if current.Status != api.SessionStatusIdle || loop.Waits.IsSleeping(sess.ID) {
				t.Fatalf("status=%q sleeping=%v", current.Status, loop.Waits.IsSleeping(sess.ID))
			}
			testutil.FailErr(t, "replay completed notification", mgr.Runner.Settlement.CompleteWorkflow(ctx, sess.ID, "finished-run"))
			assertNoSessionIdleEvent(t, eventCh)
			if mgr.Runner.Settlement.PendingWorkflow(sess.ID) {
				t.Fatal("completed notification retained after settlement")
			}
		})
	}
}

func TestWorkflowCompletionDoesNotSettleAnotherActiveRun(t *testing.T) {
	ctx := t.Context()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	source := &settlementWorkflowSource{active: &api.WorkflowRun{ID: "new-run", Status: api.WorkflowRunStatusRunning}}
	loopWorkflowFixture2 := source
	mgr.SetLoopWorkflowSource(&loopwake.WorkflowDomains{Runs: loopWorkflowFixture2, Approvals: loopWorkflowFixture2, Obligations: loopWorkflowFixture2})
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "mark busy", st.Sessions.SetSessionStatus(ctx, sess.ID, api.SessionStatusBusy))
	testutil.FailErr(t, "deliver stale completion", mgr.Runner.Settlement.CompleteWorkflow(ctx, sess.ID, "old-run"))
	current, err := st.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "read current session", err)
	if current.Status != api.SessionStatusBusy {
		t.Fatal("old workflow settled the active run")
	}
	if mgr.Runner.Settlement.PendingWorkflow(sess.ID) {
		t.Fatal("stale notification retained")
	}
}

func TestWorkflowCompletionRetriesLookupFailure(t *testing.T) {
	ctx := t.Context()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	want := errors.New("workflow store unavailable")
	source := &settlementWorkflowSource{err: want}
	loopWorkflowFixture3 := source
	mgr.SetLoopWorkflowSource(&loopwake.WorkflowDomains{Runs: loopWorkflowFixture3, Approvals: loopWorkflowFixture3, Obligations: loopWorkflowFixture3})
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "mark busy", st.Sessions.SetSessionStatus(ctx, sess.ID, api.SessionStatusBusy))
	if err := mgr.Runner.Settlement.CompleteWorkflow(ctx, sess.ID, "finished-run"); !errors.Is(err, want) {
		t.Fatalf("error=%v", err)
	}
	current, err := st.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "read current session", err)
	if current.Status != api.SessionStatusBusy {
		t.Fatal("lookup failure was treated as idle")
	}
	source.err = nil
	testutil.FailErr(t, "retry settlement", mgr.Runner.Settlement.SettlePending(ctx, sess.ID))
	current, err = st.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "read recovered session", err)
	if current.Status != api.SessionStatusIdle {
		t.Fatalf("status=%q", current.Status)
	}
}

func TestDiffWorkspaceSnapshots(t *testing.T) {
	baseline := map[string]WorkspaceFileFingerprint{
		"same.go":    {Size: 1, MtimeNano: 1},
		"changed.go": {Size: 1, MtimeNano: 1},
		"deleted.go": {Size: 1, MtimeNano: 1},
		"missing.go": {Size: 1, MtimeNano: 1},
	}
	current := map[string]WorkspaceFileFingerprint{
		"same.go":    {Size: 1, MtimeNano: 1},
		"changed.go": {Size: 2, MtimeNano: 2},
		"new.go":     {Size: 1, MtimeNano: 1},
	}
	want := []string{"changed.go", "deleted.go", "missing.go", "new.go"}
	if got := diffWorkspaceSnapshots(baseline, current); !reflect.DeepEqual(got, want) {
		t.Fatalf("changed paths = %v, want %v", got, want)
	}
}

type unreadableSession struct {
	store.SessionRepository
	id     string
	unread atomic.Bool
}

func (s *unreadableSession) Get(ctx context.Context, id string) (*api.Session, error) {
	if id == s.id && s.unread.Load() {
		return nil, errors.New("store cannot be read")
	}
	return s.SessionRepository.Get(ctx, id)
}

type duringStop func()

func (d duringStop) FenceWatches(context.Context, []string) error { d(); return nil }

func (duringStop) ReconcileStoppedWatches(context.Context, []string) (int, error) { return 0, nil }

// A workflow that completes without a turn, while some chat stops and its own
// chat cannot be read, keeps its settlement. The end of that stop settles it, and
// so does its loop at rest or a stop of its own, whichever comes first.
func TestAHeldWorkflowCompletionSettlesOnTheNextEvent(t *testing.T) {
	for _, event := range []string{"the other stop ends", "the loop comes to rest", "a person stops the chat"} {
		t.Run(event, func(t *testing.T) {
			ctx := t.Context()
			st := storetest.New(t, testdbseed.DefaultProjectID)
			sessions := &unreadableSession{SessionRepository: st.Sessions}
			st.Sessions = sessions
			mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
			source := &settlementWorkflowSource{}
			mgr.SetLoopWorkflowSource(&loopwake.WorkflowDomains{Runs: source, Approvals: source, Obligations: source})
			workers := &settlementWorkerQueue{}
			workers.idle.Store(true)
			mgr.SetWorkerQueue(workers, nil)
			other, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create other chat", err)
			sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create chat", err)
			testutil.FailErr(t, "mark busy", st.Sessions.SetSessionStatus(ctx, sess.ID, api.SessionStatusBusy))
			sessions.id = sess.ID

			completeUnread := func() {
				sessions.unread.Store(true)
				if err := mgr.Runner.Settlement.CompleteWorkflow(ctx, sess.ID, "finished-run"); err == nil {
					t.Fatal("completion settled without knowing whether its chat was stopping")
				}
				sessions.unread.Store(false)
				held, err := st.Sessions.Get(ctx, sess.ID)
				testutil.FailErr(t, "read held chat", err)
				if held.Status != api.SessionStatusBusy || !mgr.Runner.Settlement.PendingWorkflow(sess.ID) {
					t.Fatalf("held chat is %s, pending %v", held.Status, mgr.Runner.Settlement.PendingWorkflow(sess.ID))
				}
			}
			if event == "the other stop ends" {
				completed := false
				mgr.Stops.SetWatchStop(duringStop(func() {
					if !completed {
						completed = true
						completeUnread()
					}
				}))
				testutil.FailErr(t, "stop the other chat", mgr.Stops.Abort(ctx, other.ID, "user stopped"))
			} else {
				flight, _ := mgr.Chats.Gate.Begin(other.ID)
				defer mgr.Chats.Gate.Finish(other.ID, flight, nil)
				completeUnread()
				if event == "the loop comes to rest" {
					mgr.Coordinator.Runtime.CoordinatorLoop().Admission.BeginPromptExecution(ctx, sess.ID)()
				} else {
					testutil.FailErr(t, "stop the chat", mgr.Stops.Abort(ctx, sess.ID, "user stopped"))
				}
			}
			settled, err := st.Sessions.Get(ctx, sess.ID)
			testutil.FailErr(t, "read settled chat", err)
			if settled.Status != api.SessionStatusIdle || mgr.Runner.Settlement.PendingWorkflow(sess.ID) {
				t.Fatalf("chat is %s, pending %v", settled.Status, mgr.Runner.Settlement.PendingWorkflow(sess.ID))
			}
		})
	}
}
