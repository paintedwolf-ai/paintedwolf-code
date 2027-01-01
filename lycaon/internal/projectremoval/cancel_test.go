package projectremoval

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// cancelRun starts a removal whose body waits at a point of the test's choice.
type cancelRun struct {
	owner           *Owner
	projectID       string
	request         wire.ProjectRemovalRequest
	reached, resume chan struct{}
	done            chan struct{}
	stopHost        context.CancelFunc
}

func startCancelRun(t *testing.T, folder bool, body func(ctx context.Context, removal Removal, wait func()) error) *cancelRun {
	t.Helper()
	o, reg, id := fixture(t)
	run := &cancelRun{owner: o, projectID: id, request: wire.ProjectRemovalRequest{OperationID: uuid.NewString()}, reached: make(chan struct{}), resume: make(chan struct{}), done: make(chan struct{})}
	if folder {
		run.request.RootID = uuid.NewString()
		reg.rows[id].Roots = []project.Root{{ID: run.request.RootID, Path: t.TempDir(), IsPrimary: true}}
	}
	host, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	run.stopHost = stop
	o.Run = func(_ context.Context, work func(context.Context)) {
		go func() { defer close(run.done); work(host) }()
	}
	o.Delete = func(ctx context.Context, removal Removal) error {
		err := body(ctx, removal, func() { close(run.reached); <-run.resume })
		if err == nil {
			reg.remove(removal)
		}
		return err
	}
	_, err := o.Remove(t.Context(), id, run.request)
	testutil.FailErr(t, "accept removal", err)
	<-run.reached
	return run
}

func (r *cancelRun) cancel(t *testing.T) error {
	t.Helper()
	active, err := r.owner.Cancel(t.Context(), r.projectID, r.request.OperationID)
	if err == nil && (active.OperationID != r.request.OperationID || active.Progress == nil) {
		t.Fatalf("cancel lost the running operation: %+v", active)
	}
	return err
}

func (r *cancelRun) settled(t *testing.T) wire.ProjectRemovalResult {
	t.Helper()
	close(r.resume)
	<-r.done
	result, err := r.owner.Result(t.Context(), r.projectID, r.request.OperationID)
	testutil.FailErr(t, "read the outcome", err)
	if result.Progress != nil {
		t.Errorf("an ended removal still shows progress: %+v", result)
	}
	if err := r.cancel(t); !errors.Is(err, ErrAlreadyFinished) {
		t.Errorf("cancel of an ended removal = %v; want ErrAlreadyFinished", err)
	}
	return result
}

// A cancel wins until the point of no return and is refused after it.
func TestACancelOrThePointOfNoReturnWins(t *testing.T) {
	for subject, folder := range map[string]bool{"project": false, "folder": true} {
		t.Run(subject, func(t *testing.T) {
			retained := func(result wire.ProjectRemovalResult) bool { return !removed(result) }
			t.Run("while work stops", func(t *testing.T) {
				run := startCancelRun(t, folder, func(ctx context.Context, removal Removal, wait func()) error {
					removal.Gate.RecordWorkStopped()
					removal.Gate.RecordOverlayDiscarded()
					wait()
					return ctx.Err()
				})
				testutil.FailErr(t, "cancel", run.cancel(t))
				testutil.FailErr(t, "cancel again", run.cancel(t))
				if result := run.settled(t); !retained(result) || result.FailureCode != string(wire.ApiErrorCodeProjectRemovalCanceled) {
					t.Errorf("result = %+v; want it canceled", result)
				}
			})
			t.Run("just before the point", func(t *testing.T) {
				run := startCancelRun(t, folder, func(ctx context.Context, removal Removal, wait func()) error {
					wait()
					_, err := removal.Gate.EnterPointOfNoReturn(context.WithoutCancel(ctx))
					return err
				})
				testutil.FailErr(t, "cancel", run.cancel(t))
				if result := run.settled(t); !retained(result) || result.FailureCode != string(wire.ApiErrorCodeProjectRemovalCanceled) {
					t.Errorf("result = %+v; want it canceled", result)
				}
			})
			t.Run("after the point", func(t *testing.T) {
				run := startCancelRun(t, folder, func(ctx context.Context, removal Removal, wait func()) error {
					testutil.FailErr(t, "record files", removal.LeavesChanged([]string{"left.go"}))
					ctx, err := removal.Gate.EnterPointOfNoReturn(ctx)
					if err != nil {
						return err
					}
					wait()
					return ctx.Err()
				})
				row, _, err := run.owner.Store.read(t.Context(), run.request.OperationID)
				testutil.FailErr(t, "read the record", err)
				if row.Result.Progress == nil || row.Result.Progress.Phase == phasePreparing || len(row.Result.MergedFiles) != 1 {
					t.Errorf("record = %+v; want the point and the files recorded before it", row.Result)
				}
				if err := run.cancel(t); !errors.Is(err, ErrCancelTooLate) {
					t.Errorf("cancel = %v; want ErrCancelTooLate", err)
				}
				if result := run.settled(t); !removed(result) || result.FailureCode != "" {
					t.Errorf("result = %+v; want the removal", result)
				}
			})
			t.Run("the host stops", func(t *testing.T) {
				run := startCancelRun(t, folder, func(ctx context.Context, _ Removal, wait func()) error {
					wait()
					return ctx.Err()
				})
				run.stopHost()
				if result := run.settled(t); !retained(result) || result.FailureCode != string(wire.ApiErrorCodeProjectRemovalFailed) {
					t.Errorf("result = %+v; want a failure, not a cancel", result)
				}
			})
		})
	}
}

// Chats may be gone once a project deletion has passed its point, so what is
// left of the project says so, after a failure and after a crash.
func TestAProjectLeftAfterThePointSaysThatChatsMayBeGone(t *testing.T) {
	o, _, id := fixture(t)
	want := reasonsFor(false)
	o.Delete = func(ctx context.Context, removal Removal) error {
		if _, err := removal.Gate.EnterPointOfNoReturn(ctx); err != nil {
			return err
		}
		return errors.New("disk full")
	}
	failed, err := o.Remove(t.Context(), id, wire.ProjectRemovalRequest{OperationID: uuid.NewString()})
	testutil.FailErr(t, "remove", err)
	if failed.ProjectState != "retained" || failed.Reason != want.partial {
		t.Errorf("after a failure = %+v", failed)
	}
	for phase, reason := range map[string]string{phasePreparing: want.stoppedRetained, phaseChats: want.stoppedPartial} {
		operation := uuid.NewString()
		testutil.FailErr(t, "record a removal", o.Store.begin(t.Context(), record{ProjectID: id, Request: "{}", Result: wire.ProjectRemovalResult{
			OperationID: operation, ProjectID: id, Progress: &wire.ProjectRemovalProgress{Phase: phase},
		}}))
		after, err := o.Result(t.Context(), id, operation)
		testutil.FailErr(t, "read an interrupted removal", err)
		if after.Reason != reason {
			t.Errorf("after a crash in %s = %q; want %q", phase, after.Reason, reason)
		}
	}
}
