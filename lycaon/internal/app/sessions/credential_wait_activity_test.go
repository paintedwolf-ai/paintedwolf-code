package sessions

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type recordedActivity struct {
	events chan api.ActivityEvent
}

func (r *recordedActivity) PublishActivity(_ context.Context, projectID, sessionID string, ev api.ActivityEvent) {
	if projectID != "proj-1" || sessionID != ev.SessionID {
		panic("activity published outside the waiting session")
	}
	r.events <- ev
}

func (r *recordedActivity) next(t *testing.T) api.ActivityEvent {
	t.Helper()
	select {
	case ev := <-r.events:
		return ev
	case <-t.Context().Done():
		t.Fatal("no activity published")
		return api.ActivityEvent{}
	}
}

func (r *recordedActivity) none(t *testing.T) {
	t.Helper()
	select {
	case ev := <-r.events:
		t.Fatalf("unexpected activity %+v", ev)
	default:
	}
}

// blockedCredentialWait holds the root's build and returns the activity
// recorder and the tick that stands in for the wait clock.
func blockedCredentialWait(t *testing.T) (*credentialFiles, *recordedActivity, chan time.Time, func()) {
	t.Helper()
	files := credentialFilesFixture(t)
	attachCredentialRoot(t, files)
	recorder := &recordedActivity{events: make(chan api.ActivityEvent, 8)}
	ticks := make(chan time.Time)
	files.index.events = recorder
	files.index.after = func(time.Duration) <-chan time.Time { return ticks }
	release, err := files.index.access.Acquire(t.Context(), credentialRootKey("proj-1", "r1"))
	testutil.FailErr(t, "hold root access", err)
	release = sync.OnceFunc(release)
	// The test context is already cancelled when cleanups run.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		testutil.FailErr(t, "stop index", files.closeCredentialIndex(ctx))
	})
	t.Cleanup(release)
	return files, recorder, ticks, release
}

func TestCredentialWaitShowsOneLeasePerRoot(t *testing.T) {
	files, recorder, ticks, release := blockedCredentialWait(t)
	armed := make(chan struct{}, 8)
	baseAfter := files.index.after
	files.index.after = func(d time.Duration) <-chan time.Time {
		armed <- struct{}{}
		return baseAfter(d)
	}
	result := make(chan error, 1)
	go func() {
		result <- files.Await(t.Context(), tools.CredentialWait{ProjectID: "proj-1", SessionID: "session-1"})
	}()
	<-armed
	// The timer is armed before the build starts. Both observations need
	// the same step, which cannot advance past the held access lock.
	testutil.WaitFor(t, "credential step waiting for root access", func() bool {
		files.index.mu.Lock()
		defer files.index.mu.Unlock()
		root := files.index.roots[credentialRootKey("proj-1", "r1")]
		return root != nil && root.applying
	})
	ticks <- time.Now()
	active := recorder.next(t)
	<-armed
	if active.Kind != api.ActivityKindIndexingCredentials || active.Status != api.ActivityStatusActive || active.SessionID != "session-1" ||
		active.Indexing == nil || active.Indexing.RootID != "r1" || active.Indexing.RootLabel != "root" {
		t.Fatalf("active lease = %+v", active)
	}
	// Unchanged counts do not republish the lease. Wait for the next timer arm
	// so show() has finished reading the unchanged counts before release() advances them.
	ticks <- time.Now()
	<-armed
	recorder.none(t)
	release()
	testutil.FailErr(t, "await credentials", <-result)
	done := recorder.next(t)
	if done.ActivityID != active.ActivityID || done.Status != api.ActivityStatusDone {
		t.Fatalf("done lease = %+v, opened %s", done, active.ActivityID)
	}
	recorder.none(t)
}

func TestCredentialWaitClosesItsLeaseWhenCancelled(t *testing.T) {
	files, recorder, ticks, release := blockedCredentialWait(t)
	defer release()
	ctx, cancel := context.WithCancel(t.Context())
	result := make(chan error, 1)
	go func() {
		result <- files.Await(ctx, tools.CredentialWait{ProjectID: "proj-1", SessionID: "session-1"})
	}()
	ticks <- time.Now()
	active := recorder.next(t)
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled wait = %v", err)
	}
	done := recorder.next(t)
	if done.ActivityID != active.ActivityID || done.Status != api.ActivityStatusDone {
		t.Fatalf("done lease = %+v, opened %s", done, active.ActivityID)
	}
}

func TestCredentialWaitWithoutSessionPublishesNothing(t *testing.T) {
	files, recorder, ticks, release := blockedCredentialWait(t)
	entered := credentialWaitEntered(t, "r1", "")
	var arms atomic.Int64
	files.index.after = func(time.Duration) <-chan time.Time {
		arms.Add(1)
		return ticks
	}
	result := make(chan error, 1)
	go func() { result <- awaitCredentials(t.Context(), files) }()
	testutil.AwaitClosed(t, "sessionless waiter joins held build", entered)
	release()
	testutil.FailErr(t, "await credentials", <-result)
	if arms.Load() != 0 {
		t.Fatal("a wait without a session armed the activity clock")
	}
	recorder.none(t)
}

func TestCredentialWaitShownAfterFastBuildPublishesNothing(t *testing.T) {
	files, recorder, _, release := blockedCredentialWait(t)
	release()
	testutil.FailErr(t, "await credentials", files.Await(t.Context(), tools.CredentialWait{ProjectID: "proj-1", SessionID: "session-1"}))
	recorder.none(t)
}

func TestCredentialWaitProjectsCallAttributionStepReasonAndMonotonicCounts(t *testing.T) {
	files, recorder, _, release := blockedCredentialWait(t)
	var tickMu sync.Mutex
	var waiters []chan time.Time
	armed := make(chan struct{}, 16)
	files.index.after = func(time.Duration) <-chan time.Time {
		ch := make(chan time.Time, 1)
		tickMu.Lock()
		waiters = append(waiters, ch)
		tickMu.Unlock()
		armed <- struct{}{}
		return ch
	}
	awaitArmed := func(desc string) {
		t.Helper()
		select {
		case <-armed:
		case <-t.Context().Done():
			t.Fatalf("timed out waiting for timer arm: %s", desc)
		}
	}
	// Fire only the most recently armed timer so an already-shown waiter never
	// receives a stray tick after release().
	fireLatestTick := func() {
		t.Helper()
		tickMu.Lock()
		n := len(waiters)
		if n == 0 {
			tickMu.Unlock()
			t.Fatal("no armed timer to fire")
		}
		ch := waiters[n-1]
		waiters = waiters[:n-1]
		tickMu.Unlock()
		ch <- time.Now()
	}

	coordCtx := observability.WithCallIdentity(t.Context(), observability.CallIdentity{
		SessionID: "session-1",
		TurnID:    "turn-1",
		AttemptID: "attempt-1",
		CallID:    "call-coord-1",
		Role:      observability.CallRoleCoordinator,
	})
	utilCtx := observability.WithCallIdentity(t.Context(), observability.CallIdentity{
		SessionID: "session-1",
		CallID:    "call-title-1",
		Role:      observability.CallRoleUtility,
	})

	coordDone := make(chan error, 1)
	utilDone := make(chan error, 1)
	go func() {
		coordDone <- files.Await(coordCtx, tools.CredentialWait{ProjectID: "proj-1", SessionID: "session-1"})
	}()
	awaitArmed("coordinator initial timer")
	fireLatestTick()
	coordActive := recorder.next(t)
	awaitArmed("coordinator re-arm")

	if coordActive.TurnID != "turn-1" || coordActive.AttemptID != "attempt-1" || coordActive.CallID != "call-coord-1" ||
		coordActive.Role != api.ActivityCallRoleCoordinator || coordActive.LocalPhase != api.ActivityLocalPhaseCredentialWait {
		t.Fatalf("coordinator wait missing attribution: %+v", coordActive)
	}
	if coordActive.Indexing == nil || coordActive.Indexing.StepReason != api.CredentialIndexingStepReasonColdAdmit {
		t.Fatalf("expected cold_admit step_reason, got %+v", coordActive.Indexing)
	}

	// Overlapping utility waiter gets its own utility-attributed lease.
	go func() {
		utilDone <- files.Await(utilCtx, tools.CredentialWait{ProjectID: "proj-1", SessionID: "session-1"})
	}()
	awaitArmed("utility initial timer")
	fireLatestTick()
	utilActive := recorder.next(t)
	awaitArmed("utility re-arm")
	if utilActive.Role != api.ActivityCallRoleUtility || utilActive.CallID != "call-title-1" || utilActive.ActivityID == coordActive.ActivityID {
		t.Fatalf("utility wait attribution mismatch: %+v", utilActive)
	}

	release()
	testutil.FailErr(t, "coordinator await", <-coordDone)
	testutil.FailErr(t, "utility await", <-utilDone)

	doneIDs := map[string]bool{}
	for range 2 {
		ev := recorder.next(t)
		if ev.Status != api.ActivityStatusDone {
			t.Fatalf("expected done edge, got %+v", ev)
		}
		doneIDs[ev.ActivityID] = true
	}
	if !doneIDs[coordActive.ActivityID] || !doneIDs[utilActive.ActivityID] {
		t.Fatalf("missing done edges: got %+v", doneIDs)
	}
	recorder.none(t)
}

func TestCredentialWaitClosesLeaseOnRootWithdrawalAndSimultaneousRoots(t *testing.T) {
	files, recorder, ticks, release := blockedCredentialWait(t)
	defer release()

	// Attach a second root while r1 is blocked.
	r2Dir := t.TempDir()
	err := files.queries.CreateProjectRoot(t.Context(), db.CreateProjectRootParams{
		ID:        "r2",
		ProjectID: "proj-1",
		Path:      r2Dir,
		Label:     "extra_root",
		IsPrimary: 0,
		AddedAt:   "2026-01-01T00:00:00Z",
		Kind:      "attached",
	})
	testutil.FailErr(t, "attach second root", err)

	coordCtx := observability.WithCallIdentity(t.Context(), observability.CallIdentity{
		SessionID: "session-1",
		TurnID:    "turn-2",
		AttemptID: "attempt-2",
		CallID:    "call-coord-2",
		Role:      observability.CallRoleCoordinator,
	})
	result := make(chan error, 1)
	go func() {
		result <- files.Await(coordCtx, tools.CredentialWait{ProjectID: "proj-1", SessionID: "session-1"})
	}()
	ticks <- time.Now()
	active := recorder.next(t)
	if active.Status != api.ActivityStatusActive || active.Indexing == nil || active.Indexing.RootID != "r1" {
		t.Fatalf("expected active lease on r1, got %+v", active)
	}

	// Remove r1 from project_roots and reconcile while the waiter is blocked,
	// then release the root lock WITHOUT cancelling the waiter: Await must close
	// r1's lease and finish on r2, and the withdrawal closes r1's anchor.
	files.index.mu.Lock()
	r1 := files.index.roots[credentialRootKey("proj-1", "r1")]
	files.index.mu.Unlock()
	err = files.index.files.queries.DeleteProjectRoot(t.Context(), db.DeleteProjectRootParams{ProjectID: "proj-1", ID: "r1"})
	testutil.FailErr(t, "delete r1 project root", err)
	_, err = files.index.admit(t.Context(), "proj-1")
	testutil.FailErr(t, "reconcile the removed root", err)
	release()

	testutil.FailErr(t, "await after r1 withdrawal", testutil.Receive(t, "await completion after r1 withdrawal", result))
	done := recorder.next(t)
	if done.ActivityID != active.ActivityID || done.Status != api.ActivityStatusDone {
		t.Fatalf("expected r1 lease closed on withdrawal, got %+v", done)
	}
	files.index.mu.Lock()
	_, r1StillPresent := files.index.roots[credentialRootKey("proj-1", "r1")]
	r1Anchor := r1.anchor
	files.index.mu.Unlock()
	if r1StillPresent {
		t.Fatal("withdrawn root r1 still present in credential index")
	}
	if r1Anchor != nil && !r1Anchor.isClosed() {
		t.Fatal("withdrawn root r1 anchor was not closed")
	}
}
