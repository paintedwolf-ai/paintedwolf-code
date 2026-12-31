package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type capturingWorkerAbort struct {
	called    atomic.Bool
	calledCh  chan struct{}
	calledOne sync.Once
	sessionID string
	projectID string
	reason    string
	err       error
}

func (c *capturingWorkerAbort) AbortAllWorkers(_ context.Context, sessionID, projectDir, reason string) error {
	c.called.Store(true)
	if c.calledCh != nil {
		c.calledOne.Do(func() { close(c.calledCh) })
	}
	c.sessionID = sessionID
	c.projectID = projectDir
	c.reason = reason
	return c.err
}

func (c *capturingWorkerAbort) AbortWorkersForRoot(_ context.Context, _, _ string, _ []projectroot.RootRef, reason string) error {
	c.called.Store(true)
	if c.calledCh != nil {
		c.calledOne.Do(func() { close(c.calledCh) })
	}
	c.reason = reason
	return c.err
}

func TestAbortRequiresSessionID(t *testing.T) {
	mgr := NewHost(storetest.New(t, testdbseed.DefaultProjectID), Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	err := mgr.Stops.Abort(context.Background(), "", "")
	if err == nil {
		t.Fatal("expected error for empty session id")
	}
	err = mgr.Stops.Abort(context.Background(), "   ", "")
	if err == nil {
		t.Fatal("expected error for whitespace-only session id")
	}
}

func TestAbortSignalsAndStopsWorkersBeforeSessionRuntimeGate(t *testing.T) {
	ctx := context.Background()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "mark busy", st.Sessions.SetSessionStatus(ctx, sess.ID, api.SessionStatusBusy))

	canceled := make(chan struct{})
	var cancelOnce sync.Once
	mgr.Runner.Execution.RegisterCancel(sess.ID, func(error) { cancelOnce.Do(func() { close(canceled) }) })
	abort := &capturingWorkerAbort{calledCh: make(chan struct{})}
	mgr.SetSessionWorkerAbort(abort)
	gate := mgr.Runner.Execution.Prompt.Acquire(sess.ID)
	gate.Lock()
	done := make(chan error, 1)
	go func() { done <- mgr.Stops.Abort(ctx, sess.ID, "stop") }()
	select {
	case <-canceled:
	case <-t.Context().Done():
		t.Fatal("abort did not signal prompt cancellation before waiting for the session gate")
	}
	select {
	case <-abort.calledCh:
	case <-t.Context().Done():
		t.Fatal("worker teardown did not begin while the turn was releasing the session gate")
	}
	got, err := st.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "get gated session", err)
	if got.Status != api.SessionStatusBusy {
		t.Fatalf("status = %s before gate release, want busy", got.Status)
	}
	gate.Unlock()
	testutil.FailErr(t, "abort", <-done)
	if !abort.called.Load() {
		t.Fatal("worker teardown did not run after the session gate opened")
	}
}

func TestAbortPropagatesUserReason(t *testing.T) {
	ctx := context.Background()
	store := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(store, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	abort := &capturingWorkerAbort{}
	mgr.SetSessionWorkerAbort(abort)

	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{
		Posture: api.SessionPostureBuild,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create session", err)
	testutil.FailErr(t, "SetSessionStatus busy", store.Sessions.SetSessionStatus(ctx, sess.ID, api.SessionStatusBusy))

	testutil.FailErr(t, "Abort", mgr.Stops.Abort(ctx, sess.ID, "explicit-stop"))
	if abort.reason != "explicit-stop" {
		t.Fatalf("expected reason propagated to worker abort, got %q", abort.reason)
	}
}

func TestAbortDefaultsReasonWhenBlank(t *testing.T) {
	ctx := context.Background()
	store := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(store, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	abort := &capturingWorkerAbort{}
	mgr.SetSessionWorkerAbort(abort)

	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{
		Posture: api.SessionPostureBuild,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create session", err)

	testutil.FailErr(t, "Abort", mgr.Stops.Abort(ctx, sess.ID, "   "))
	if strings.TrimSpace(abort.reason) == "" {
		t.Fatalf("expected reason filled with default, got %q", abort.reason)
	}
}

func TestAbortWithoutWorkerAbortHookStillMarksIdle(t *testing.T) {
	ctx := context.Background()
	store := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(store, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	// No SetSessionWorkerAbort: abort still marks the session idle.

	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{
		Posture: api.SessionPostureBuild,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create session", err)
	testutil.FailErr(t, "SetSessionStatus busy", store.Sessions.SetSessionStatus(ctx, sess.ID, api.SessionStatusBusy))

	testutil.FailErr(t, "Abort", mgr.Stops.Abort(ctx, sess.ID, ""))
	got, err := store.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "Get session", err)
	if got.Status != api.SessionStatusIdle {
		t.Fatalf("status = %q, want idle even with no worker abort hook", got.Status)
	}
}

func TestAbortReportsWorkerAbortErrorAndStillSettlesSessionIdle(t *testing.T) {
	ctx := context.Background()
	store := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(store, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	abort := &capturingWorkerAbort{err: context.DeadlineExceeded}
	mgr.SetSessionWorkerAbort(abort)

	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{
		Posture: api.SessionPostureBuild,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create session", err)
	testutil.FailErr(t, "SetSessionStatus busy", store.Sessions.SetSessionStatus(ctx, sess.ID, api.SessionStatusBusy))

	err = mgr.Stops.Abort(ctx, sess.ID, "")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Abort error = %v, want deadline exceeded", err)
	}
	got, err := store.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "Get session", err)
	if got.Status != api.SessionStatusIdle {
		t.Fatalf("status = %q, want idle after stop step error", got.Status)
	}
}

type failingCheckpointStop struct {
	err error
}

func (f failingCheckpointStop) CancelPendingForSession(context.Context, string, string) error {
	return f.err
}

func TestAbortCheckpointErrorStillSettlesSessionIdle(t *testing.T) {
	ctx := context.Background()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	checkpointErr := errors.New("checkpoint cancel failed")
	mgr.Stops.SetCheckpointStop(failingCheckpointStop{err: checkpointErr})

	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "mark busy", st.Sessions.SetSessionStatus(ctx, sess.ID, api.SessionStatusBusy))

	err = mgr.Stops.Abort(ctx, sess.ID, "stop")
	if !errors.Is(err, checkpointErr) {
		t.Fatalf("Abort error = %v, want %v", err, checkpointErr)
	}
	got, err := st.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "get session", err)
	if got.Status != api.SessionStatusIdle {
		t.Fatalf("status = %q, want idle", got.Status)
	}
}

type deadlineAwareWorkerAbort struct {
	calls          atomic.Int32
	expiredOnEntry atomic.Bool
}

func (d *deadlineAwareWorkerAbort) AbortAllWorkers(ctx context.Context, _, _, _ string) error {
	d.calls.Add(1)
	if ctx.Err() != nil {
		d.expiredOnEntry.Store(true)
	}
	<-ctx.Done()
	return nil
}

func (d *deadlineAwareWorkerAbort) AbortWorkersForRoot(ctx context.Context, _, _ string, _ []projectroot.RootRef, _ string) error {
	<-ctx.Done()
	return nil
}

func TestAbortBoundsSlowWorkerReleaseWithTimeout(t *testing.T) {
	ctx := context.Background()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	mgr.Stops.SetWorkerReleaseTimeout(30 * time.Millisecond)
	abort := &deadlineAwareWorkerAbort{}
	mgr.SetSessionWorkerAbort(abort)

	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "mark busy", st.Sessions.SetSessionStatus(ctx, sess.ID, api.SessionStatusBusy))

	start := time.Now()
	testutil.FailErr(t, "abort with slow worker", mgr.Stops.Abort(ctx, sess.ID, "stop"))
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Abort took %v, want bounded by worker release timeout", elapsed)
	}
	if got := abort.calls.Load(); got != 2 {
		t.Fatalf("AbortAllWorkers calls = %d, want 2", got)
	}
	if abort.expiredOnEntry.Load() {
		t.Fatal("worker sweep started with an expired release context")
	}
	got, err := st.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "get session", err)
	if got.Status != api.SessionStatusIdle {
		t.Fatalf("status = %q, want idle", got.Status)
	}
}

type blockingWorkflowStop struct {
	calls   atomic.Int32
	started chan struct{}
	release chan struct{}
}

func (s *blockingWorkflowStop) StopSession(context.Context, string, string) error {
	if s.calls.Add(1) == 1 {
		close(s.started)
	}
	<-s.release
	return nil
}

func TestConcurrentAbortCallsShareOneStopFlight(t *testing.T) {
	ctx := context.Background()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	stop := &blockingWorkflowStop{started: make(chan struct{}), release: make(chan struct{})}
	mgr.Stops.SetWorkflowStop(stop)

	first := make(chan error, 1)
	go func() { first <- mgr.Stops.Abort(ctx, sess.ID, "stop") }()
	<-stop.started
	admitted := false
	if err := mgr.Chats.Gate.WithSessionTreeAdmission(ctx, sess.ID, func() error {
		admitted = true
		return nil
	}); !errors.Is(err, lifecycle.ErrStopping) {
		t.Fatalf("admission error = %v, want session stopping", err)
	}
	if admitted {
		t.Fatal("new session-tree work was admitted during stop")
	}
	followerCtx, cancelFollower := context.WithCancel(ctx)
	cancelFollower()
	if err := mgr.Stops.Abort(followerCtx, sess.ID, "stop"); !errors.Is(err, context.Canceled) {
		t.Fatalf("follower abort error = %v, want context canceled", err)
	}
	close(stop.release)
	testutil.FailErr(t, "first abort", <-first)
	if got := stop.calls.Load(); got != 1 {
		t.Fatalf("workflow stop calls = %d, want one", got)
	}
}

func TestPreStopTurnCannotDrainAfterStopCompletes(t *testing.T) {
	ctx := context.Background()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	turn, err := mgr.Chats.Gate.Capture(ctx, sess.ID)
	testutil.FailErr(t, "capture turn", err)
	flight, leader := mgr.Chats.Gate.Begin(sess.ID)
	if !leader {
		t.Fatal("first stop was not leader")
	}
	mgr.Chats.Gate.Finish(sess.ID, flight, nil)
	if mgr.Chats.Gate.MayDrain(turn) {
		t.Fatal("pre-stop turn was allowed to drain queued or loop-wake work")
	}
}

func TestAbortUnknownSessionReturnsError(t *testing.T) {
	mgr := NewHost(storetest.New(t, testdbseed.DefaultProjectID), Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	err := mgr.Stops.Abort(context.Background(), "no-such-session", "")
	if err == nil {
		t.Fatal("expected error for unknown session id")
	}
}

func TestAbortLeaderOutlivesRequestCancellation(t *testing.T) {
	st := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "mark busy", st.Sessions.SetSessionStatus(t.Context(), sess.ID, api.SessionStatusBusy))
	requestCtx, cancel := context.WithCancel(t.Context())
	cancel()
	testutil.FailErr(t, "abort after request cancellation", mgr.Stops.Abort(requestCtx, sess.ID, "stop"))
	stopped, err := st.Sessions.Get(t.Context(), sess.ID)
	testutil.FailErr(t, "get stopped session", err)
	if stopped.Status != api.SessionStatusIdle {
		t.Fatalf("status = %q, want idle", stopped.Status)
	}
}

func TestAbortPropagatesProjectDirToWorkerAbort(t *testing.T) {
	ctx := context.Background()
	store := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(store, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	abort := &capturingWorkerAbort{}
	mgr.SetSessionWorkerAbort(abort)

	// Session.ProjectDir is the 4th positional arg to Create, not req.ProjectDir —
	// that's what Abort reads back to feed the worker abort hook.
	projectDir := t.TempDir()
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{
		Posture: api.SessionPostureBuild,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create session", err)
	testdbseed.BindSessionWorkspace(t, store.DB(), sess.ID, projectDir)
	sess, err = store.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "Get session", err)

	testutil.FailErr(t, "Abort", mgr.Stops.Abort(ctx, sess.ID, ""))
	if abort.projectID != testdbseed.DefaultProjectID {
		t.Fatalf("worker abort projectID=%q want %q", abort.projectID, testdbseed.DefaultProjectID)
	}
}

type treeOnlyStopStore struct{ store.SessionRepository }

func (s treeOnlyStopStore) List(context.Context) ([]*api.Session, error) {
	return nil, errors.New("stop must not list unrelated sessions")
}

func TestAbortDoesNotListUnrelatedSessions(t *testing.T) {
	st := storetest.New(t, testdbseed.DefaultProjectID)
	st.Sessions = treeOnlyStopStore{st.Sessions}
	root, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create stop root", err)
	_, err = st.Sessions.CreateChild(t.Context(), root, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create stop child", err)
	mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	testutil.FailErr(t, "stop tree without global session list", mgr.Stops.Abort(t.Context(), root.ID, "user stopped"))
}

// promptStep is how far a prompt had come when the person stopped the chat.
type promptStep string

const (
	stepSent    promptStep = "sent"
	stepWaiting promptStep = "waiting"
	stepTaken   promptStep = "taken"
	stepOpening promptStep = "opening its turn"
	stepOpened  promptStep = "turn opened"
	stepStored  promptStep = "message stored"
)

// stopAtTurn stops the chat when a turn reaches a step.
type stopAtTurn struct {
	store.TurnRepository
	step promptStep
	stop func()
	once sync.Once
	// reached says that a turn came to the step.
	reached atomic.Bool
}

// checkReached fails, after a drain, if no turn came to the step: then nothing
// has asked for the stop.
func (s *stopAtTurn) checkReached(t *testing.T) {
	t.Helper()
	if !s.reached.Load() {
		t.Fatalf("no turn came to %q", s.step)
	}
}

func (s *stopAtTurn) reach(ctx context.Context, step promptStep) {
	if step == s.step {
		s.once.Do(func() {
			s.reached.Store(true)
			go s.stop()
			<-ctx.Done()
		})
	}
}

func (s *stopAtTurn) BeginTurn(ctx context.Context, in store.TurnStart) (store.TurnExecution, error) {
	s.reach(ctx, stepOpening)
	turn, err := s.TurnRepository.BeginTurn(ctx, in)
	s.reach(ctx, stepOpened)
	return turn, err
}

func (s *stopAtTurn) CheckpointTurn(ctx context.Context, turnID, attemptID string, phase store.TurnPhase, checkpoint string) error {
	s.reach(ctx, stepStored)
	return s.TurnRepository.CheckpointTurn(ctx, turnID, attemptID, phase, checkpoint)
}

// signalledClaim reports the first draft taken for a turn.
type signalledClaim struct {
	store.SubmissionRepository
	taken chan struct{}
	once  sync.Once
}

func (s *signalledClaim) ClaimPromptSubmissions(ctx context.Context, ids []string) ([]store.PromptSubmission, bool, error) {
	rows, all, err := s.SubmissionRepository.ClaimPromptSubmissions(ctx, ids)
	s.once.Do(func() { close(s.taken) })
	return rows, all, err
}

// begunStop reports that a stop has closed admission.
type begunStop struct {
	begun chan struct{}
	once  sync.Once
}

func (s *begunStop) FenceWatches(context.Context, []string) error {
	s.once.Do(func() { close(s.begun) })
	return nil
}

func (*begunStop) ReconcileStoppedWatches(context.Context, []string) (int, error) { return 0, nil }

// After a stop, a person's text stands in the chat or in the draft, in exactly
// one of them, however far the prompt had come. One whose turn had not opened is
// a draft again that only the person starts. What the person was sending in the
// open turn is a draft too, which they can change again.
func TestAStoppedPromptStandsInTheChatOrInTheDraft(t *testing.T) {
	kinds := []struct {
		name  string
		texts []string
		// request is how many of them are asked first, as one message.
		request int
		// reversed drafts were put in another order before they were linked.
		reversed bool
		// attach adds what a draft cannot hold.
		attach func(*testing.T, *store.Repositories, string, *promptinput.Input)
	}{
		{name: "one draft", texts: replayTexts[:1], request: 1},
		{name: "linked drafts", texts: replayTexts[:2], request: 2},
		{name: "linked in another order", texts: replayTexts, request: 3, reversed: true},
		{name: "linked command first", texts: []string{"/plan the parser.", replayTexts[0]}, request: 1},
		{name: "linked command in the middle", texts: []string{replayTexts[0], "/plan the parser.", replayTexts[1]}, request: 1},
		{name: "pointing at a file", texts: []string{pointingText}, request: 1, attach: func(t *testing.T, repos *store.Repositories, session string, in *promptinput.Input) {
			in.SourceContext = fileContext(t, repos, session)
		}},
		{name: "with a file", texts: replayTexts[:1], request: 1, attach: func(_ *testing.T, _ *store.Repositories, _ string, in *promptinput.Input) {
			in.ContentParts = []api.MessageContentPart{{
				Content: in.Text, Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser, TrustTier: api.ContentTrustTierTrusted,
			}, {
				Content: "attached", Origin: api.MessageOriginAttachment, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierUntrusted,
			}}
		}},
	}
	for _, kind := range kinds {
		for _, step := range []promptStep{stepSent, stepWaiting, stepTaken, stepOpening, stepOpened, stepStored} {
			for _, sending := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/sending=%v", kind.name, step, sending), func(t *testing.T) {
					ctx := t.Context()
					repos := storetest.New(t, testdbseed.DefaultProjectID)
					claims := &signalledClaim{SubmissionRepository: repos.Submissions, taken: make(chan struct{})}
					turns := &stopAtTurn{TurnRepository: repos.Turns, step: step}
					repos.Submissions, repos.Turns = claims, turns
					mgr := newTestManagerWithStore(t, repos)
					stopBegun := &begunStop{begun: make(chan struct{})}
					mgr.Stops.SetWatchStop(stopBegun)
					sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
					testutil.FailErr(t, "create session", err)
					testdbseed.BindSessionWorkspace(t, repos.DB(), sess.ID, t.TempDir())

					stopped := make(chan error, 1)
					stop := func() {
						var err error
						if draft := mgr.Chats.Drafts.Snapshot(sess.ID); sending && len(draft.QueueItems) > 0 {
							err = repos.Sessions.SetSessionStatus(ctx, sess.ID, api.SessionStatusBusy)
							if err == nil {
								_, err = mgr.Chats.Drafts.Send(ctx, sess.ID, draft.Revision)
							}
						}
						stopped <- errors.Join(err, mgr.Stops.Abort(ctx, sess.ID, "user stopped"))
					}
					turns.stop = stop

					var ids []string
					for _, text := range kind.texts {
						in := promptinput.Input{TurnKind: turnkind.User, Text: text}
						if kind.attach != nil {
							kind.attach(t, repos, sess.ID, &in)
						}
						row, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), text, in)
						testutil.FailErr(t, "admit the prompt", err)
						ids = append(ids, row.ID)
						if step != stepSent && kind.attach == nil {
							testutil.FailErr(t, "place the draft", mgr.Submissions.RouteDraft(ctx, row, text))
						}
					}
					texts := slices.Clone(kind.texts)
					if len(ids) > 1 && step != stepSent {
						draft := mgr.Chats.Drafts.Snapshot(sess.ID)
						if kind.reversed {
							slices.Reverse(ids)
							slices.Reverse(texts)
							draft, err = mgr.Chats.Drafts.Reorder(ctx, sess.ID, draft.Revision, ids)
							testutil.FailErr(t, "reorder the drafts", err)
						}
						_, err = mgr.Chats.Drafts.Link(ctx, sess.ID, draft.Revision, ids)
						testutil.FailErr(t, "link the drafts", err)
					}

					drained := make(chan struct{})
					drain := func() {
						defer close(drained)
						mgr.Submissions.DrainQueue(ctx, sess.ID)
					}
					switch step {
					case stepSent, stepWaiting:
						close(drained)
						go stop()
					case stepTaken:
						// The lock keeps the prompt between its claim and its turn.
						lock := mgr.Runner.Execution.Prompt.Acquire(sess.ID)
						lock.Lock()
						go drain()
						if kind.attach == nil {
							<-claims.taken
						}
						go stop()
						<-stopBegun.begun
						lock.Unlock()
					default:
						drain()
						turns.checkReached(t)
					}
					testutil.FailErr(t, "stop", <-stopped)
					<-drained

					checkEachTextStandsOnce(t, "after the stop", mgr, repos, sess.ID, kind.texts)
					opened := step == stepOpened || step == stepStored
					draft := mgr.Chats.Drafts.Snapshot(sess.ID)
					if returned := (step == stepTaken || step == stepOpening) && kind.attach == nil; draft.Hold != returned {
						t.Errorf("after the stop the draft is %+v, want it held: %v", draft, returned)
					}
					stands := userTexts(t, repos, sess.ID)
					for _, item := range draft.QueueItems {
						stands = append(stands, item.Text)
					}
					if got, want := strings.Join(stands, "\n\n"), strings.Join(texts, "\n\n"); got != want {
						t.Errorf("after the stop the prompts stand as %q, want %q", got, want)
					}
					wantStatus := store.PromptSubmissionQueued
					switch {
					case opened:
						wantStatus = store.PromptSubmissionInterrupted
					case kind.attach != nil:
						wantStatus = store.PromptSubmissionCanceled
					}
					for _, id := range ids[:kind.request] {
						row, err := repos.Submissions.GetPromptSubmission(ctx, id)
						testutil.FailErr(t, "read the receipt", err)
						if row.Status != wantStatus {
							t.Errorf("after the stop a prompt is %s, want %s", row.Status, wantStatus)
						}
					}

					for _, item := range draft.QueueItems {
						row, err := repos.Submissions.GetPromptSubmission(ctx, item.ID)
						testutil.FailErr(t, "read a draft's receipt", err)
						var in promptinput.Input
						testutil.FailErr(t, "read a draft's input", in.ReadJournal(row.InputJSON))
						if in.Continuation {
							t.Errorf("the draft %q still belongs to the stopped turn", item.Text)
						}
						_, err = mgr.Chats.Drafts.UpdateText(ctx, sess.ID, mgr.Chats.Drafts.Snapshot(sess.ID).Revision, item.ID, item.Text)
						testutil.FailErr(t, "edit a draft after the stop", err)
					}

					// The next waiting draft starts after a stop, a returned one does not.
					chat := userTexts(t, repos, sess.ID)
					mgr.Submissions.DrainQueue(ctx, sess.ID)
					checkEachTextStandsOnce(t, "after the next drain", mgr, repos, sess.ID, kind.texts)
					if (draft.Hold || opened && kind.request == len(ids)) && !slices.Equal(userTexts(t, repos, sess.ID), chat) {
						t.Errorf("a stopped prompt started again: %q", userTexts(t, repos, sess.ID))
					}

					after := newTestManagerWithStore(t, repos)
					_, err = after.Submissions.RecoverPromptSubmissions(ctx)
					testutil.FailErr(t, "recover the prompts", err)
					testutil.FailErr(t, "drain after a restart", after.Submissions.DrainPromptSubmissions(ctx, sess.ID))
					checkEachTextStandsOnce(t, "after a restart", after, repos, sess.ID, kind.texts)
				})
			}
		}
	}
}

// A host turn that a restart left waiting has nobody's text to keep: a stop
// cancels it and ends its turn, and nothing the host wrote for the model stands
// in the chat or in the draft.
func TestAStopEndsAWaitingHostTurnWithoutText(t *testing.T) {
	for _, stopped := range []string{"its own chat", "a worker of the chat"} {
		for _, opened := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/opened=%v", stopped, opened), func(t *testing.T) {
				ctx := t.Context()
				before, repos := newTestManager(t)
				sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
				testutil.FailErr(t, "create session", err)
				testdbseed.BindSessionWorkspace(t, repos.DB(), sess.ID, t.TempDir())
				target := sess.ID
				if stopped != "its own chat" {
					child, err := repos.Sessions.CreateChild(ctx, sess, api.SpawnChildRequest{AgentType: "implementer"})
					testutil.FailErr(t, "create child", err)
					target = child.ID
				}
				in := promptinput.Input{
					TurnKind: turnkind.HostSignal, SubmissionID: uuid.NewString(), Text: "The watched file changed.",
					HostSignal: &promptinput.HostSignal{Kind: api.MessageKindHostLoopWake, ID: "loop_wake"},
				}
				input, err := json.Marshal(in)
				testutil.FailErr(t, "encode the host turn", err)
				_, _, err = repos.Submissions.PutPromptSubmission(ctx, store.PromptSubmission{
					ID: in.SubmissionID, SessionID: sess.ID, ProjectID: sess.ProjectID, InputDigest: "wake", InputJSON: string(input),
					Origin: store.PromptSubmissionOriginLoopWake,
				})
				testutil.FailErr(t, "admit the host turn", err)
				if opened {
					_, claimed, err := repos.Submissions.ClaimPromptSubmission(ctx, in.SubmissionID)
					testutil.FailErr(t, "claim the host turn", err)
					if !claimed {
						t.Fatal("the host turn was not claimed")
					}
					_, err = before.Runner.Turns.Begin(ctx, sess, in)
					testutil.FailErr(t, "open the host turn", err)
					_, err = repos.Turns.RecoverTurns(ctx)
					testutil.FailErr(t, "recover the turn", err)
					recovered, err := before.Submissions.RecoverPromptSubmissions(ctx)
					testutil.FailErr(t, "recover the receipts", err)
					if !slices.Equal(queuedIDs(recovered), []string{in.SubmissionID}) {
						t.Fatalf("recovered %v, want the host turn", recovered)
					}
				}
				mgr := newTestManagerWithStore(t, repos)
				testutil.FailErr(t, "stop", mgr.Stops.Abort(ctx, target, "user stopped"))
				testutil.FailErr(t, "drain after the stop", mgr.Submissions.DrainPromptSubmissions(ctx, sess.ID))

				row, err := repos.Submissions.GetPromptSubmission(ctx, in.SubmissionID)
				testutil.FailErr(t, "read the receipt", err)
				if row.Status != store.PromptSubmissionCanceled {
					t.Errorf("the host turn is %s after the stop, want canceled", row.Status)
				}
				messages, err := repos.Transcript.GetMessages(ctx, sess.ID)
				testutil.FailErr(t, "read the messages", err)
				if draft := mgr.Chats.Drafts.Snapshot(sess.ID); len(messages) != 0 || len(draft.QueueItems) != 0 || draft.Hold {
					t.Errorf("a stopped host turn left messages %+v and the draft %+v", messages, draft)
				}
				var open int
				testutil.FailErr(t, "count the open turns", repos.DB().QueryRowContext(ctx,
					`SELECT count(*) FROM turns WHERE session_id = ? AND status IN ('running', 'recovering')`, sess.ID).Scan(&open))
				if open != 0 {
					t.Errorf("%d host turns still wait to run", open)
				}
			})
		}
	}
}

func queuedIDs(ps []store.QueuedPrompt) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.ID
	}
	return out
}
