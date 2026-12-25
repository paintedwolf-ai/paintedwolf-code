package projectremoval

import (
	"context"
	"errors"
	"runtime"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// A removal that was cut off owes its follow-up only if the subject is gone.
// The next start does it, and does it again as long as it fails.
func TestTheNextStartDoesWhatARemovalOwes(t *testing.T) {
	refused := errors.New("refused")
	for _, step := range []struct {
		name       string
		gone, fail bool
	}{
		{name: "before the subject went"},
		{name: "after it went", gone: true},
		{name: "after a follow-up that fails", gone: true, fail: true},
	} {
		t.Run(step.name, func(t *testing.T) {
			forEachSubject(t, func(t *testing.T, o *Owner, reg *registry, id, rootID string) {
				remove := o.Delete
				o.Delete = func(ctx context.Context, removal Removal) error {
					testutil.FailErr(t, "record what is owed", removal.Owes(FollowUp{Label: "notes", Paths: []string{"/notes"}, Chats: []ChatNotice{{ChatID: "chat"}}}))
					if step.gone {
						testutil.FailErr(t, "remove", remove(ctx, removal))
					}
					if !step.fail {
						runtime.Goexit()
					}
					return nil
				}
				stopped := make(chan struct{})
				o.Run = func(ctx context.Context, work func(context.Context)) {
					go func() { defer close(stopped); work(context.WithoutCancel(ctx)) }()
				}
				done, failure := 0, error(nil)
				if step.fail {
					failure = refused
				}
				o.FollowUp = func(_ context.Context, result wire.ProjectRemovalResult, owed FollowUp) error {
					done++
					if result.RootID != rootID || owed.Label != "notes" || len(owed.Paths) != 1 || len(owed.Chats) != 1 {
						t.Errorf("follow-up of %+v = %+v", result, owed)
					}
					return failure
				}
				req := wire.ProjectRemovalRequest{OperationID: uuid.NewString(), RootID: rootID}
				_, err := o.Remove(t.Context(), id, req)
				testutil.FailErr(t, "accept", err)
				<-stopped
				before, err := o.Result(t.Context(), id, req.OperationID)
				testutil.FailErr(t, "read before the next start", err)
				requireSettled(t, before, rootID, step.gone)
				want := 0
				if step.fail {
					want = 2
					if before.FailureCode != "" {
						t.Fatalf("outcome = %+v; a failed follow-up does not undo the removal", before)
					}
					// It holds up no other removal.
					other := addProject(t, reg)
					o.Run = func(ctx context.Context, work func(context.Context)) { work(ctx) }
					o.Delete = remove
					result, err := o.Remove(t.Context(), other.ID, wire.ProjectRemovalRequest{OperationID: uuid.NewString()})
					testutil.FailErr(t, "remove another project", err)
					requireSettled(t, result, "", true)
				} else if step.gone {
					want = 1
				}
				testutil.FailErr(t, "start again", o.Recover(t.Context()))
				row, _, err := o.Store.read(t.Context(), req.OperationID)
				testutil.FailErr(t, "read the record", err)
				if done != want || row.Settled == step.fail {
					t.Fatalf("follow-ups = %d, record = %+v; want %d", done, row, want)
				}
				failure = nil
				testutil.FailErr(t, "start once more", o.Recover(t.Context()))
				testutil.FailErr(t, "and once more", o.Recover(t.Context()))
				if step.fail {
					want++
				}
				row, _, err = o.Store.read(t.Context(), req.OperationID)
				testutil.FailErr(t, "read the record", err)
				if done != want || !row.Settled || row.FollowUp != nil {
					t.Fatalf("follow-ups = %d, record = %+v; want %d and nothing owed", done, row, want)
				}
				requireSettled(t, row.Result, rootID, step.gone)
			})
		})
	}
}

// While nobody can tell whether the subject is gone, the record keeps what it may owe.
func TestAnUnreadableSubjectKeepsTheFollowUp(t *testing.T) {
	forEachSubject(t, func(t *testing.T, o *Owner, reg *registry, id, rootID string) {
		o.Delete = func(_ context.Context, removal Removal) error {
			testutil.FailErr(t, "record what is owed", removal.Owes(FollowUp{Label: "notes"}))
			reg.remove(removal)
			reg.getError = errors.New("registry unavailable")
			return reg.getError
		}
		done := 0
		o.FollowUp = func(context.Context, wire.ProjectRemovalResult, FollowUp) error { done++; return nil }
		req := wire.ProjectRemovalRequest{OperationID: uuid.NewString(), RootID: rootID}
		if _, err := o.Remove(t.Context(), id, req); !errors.Is(err, reg.getError) {
			t.Fatalf("answer = %v; want the failed read", err)
		}
		if err := o.Recover(t.Context()); !errors.Is(err, reg.getError) || done != 0 {
			t.Fatalf("start = %v with %d follow-ups; want the failed read", err, done)
		}
		reg.getError = nil
		testutil.FailErr(t, "start again", o.Recover(t.Context()))
		if done != 1 {
			t.Fatalf("follow-ups = %d; want one", done)
		}
	})
}
