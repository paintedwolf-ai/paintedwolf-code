package session

import (
	"context"
	"errors"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/pkg/api"
)

// A stopped session can wait again once it is asked to go on: a chat by its
// person, a worker by the assignment of another round. What the host tells it
// by itself does not end the stop.
func TestAStoppedSessionWaitsAgainOnceItIsAskedToGoOn(t *testing.T) {
	const child, job = "worker-session", "job-1"
	for name, tc := range map[string]struct {
		input promptinput.Input
		waits bool
	}{
		"a person's message": {promptinput.Input{TurnKind: turnkind.User, Text: "Go on."}, true},
		"a worker's next round": {promptinput.Input{
			TurnKind: turnkind.User, Text: "Also cover the parser.", WorkerJobID: job, WorkerAssignment: true,
		}, true},
		"a host message": {promptinput.Input{
			TurnKind: turnkind.HostSignal, Text: "A command finished.",
			HostSignal: &promptinput.HostSignal{ID: "signal-1", Kind: api.MessageKindProgressUpdate},
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			database := testdbfixture.Open(t, "store.db")
			testdbseed.InsertSession(t, database, "coordinator", testdbseed.DefaultProjectID)
			testdbseed.InsertChildSession(t, database, child, "coordinator")
			testdbseed.InsertWorkerJob(t, database, job, child)
			mgr := newTestManagerWithStore(t, store.NewSQL(database))
			watches := watch.NewStore(database, testutil.NewFakeClock(time.Now()), watch.ProjectRootAuthority(database))
			mgr.Runner.Instructions.SetWatchFenceClearer(watches.ClearSessionStopFence)
			register := func(ctx context.Context) error {
				_, err := watches.Register(ctx, watch.RegisterRequest{
					Owner:      watch.Owner{Kind: watch.OwnerJob, ProjectID: testdbseed.DefaultProjectID, SessionID: child, WorkerJobID: job},
					Conditions: []awaitstore.Condition{{Kind: watch.ConditionProcessDone, Handles: []string{"command"}}},
				})
				return err
			}
			_, err := watches.FenceAndCancelSessions(ctx, []string{child})
			testutil.FailErr(t, "stop the worker", err)
			if err := register(ctx); !errors.Is(err, watch.ErrSessionStopped) {
				t.Fatalf("watch of a stopped worker: %v, want ErrSessionStopped", err)
			}

			_, err = mgr.Runner.Instructions.Apply(ctx, child, tc.input)
			testutil.FailErr(t, "apply the input", err)
			err = register(ctx)
			if tc.waits {
				testutil.FailErr(t, "watch after the input", err)
			} else if !errors.Is(err, watch.ErrSessionStopped) {
				t.Fatalf("watch after the input: %v, want ErrSessionStopped", err)
			}
		})
	}
}
