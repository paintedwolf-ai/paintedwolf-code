package chats_test

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestOutputSequenceFollowsStoredTreeDeletion(t *testing.T) {
	for _, mode := range []string{"chat", "project"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			db := storetest.New(t, "target", "other")
			host := session.NewHost(db, session.Models{Limits: settings.DefaultSessionLimits()}, nil)
			jobs := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
			t.Cleanup(func() { _ = jobs.Lifecycle.Close(context.Background()) })
			host.SetBackgroundRegistry(jobs)
			root, err := db.Sessions.Create(ctx, api.CreateSessionRequest{ProjectID: "target"}, "target")
			testutil.FailErr(t, "create root", err)
			child, err := db.Sessions.CreateChild(ctx, root, api.SpawnChildRequest{AgentType: "implementer"})
			testutil.FailErr(t, "create worker", err)
			keep, err := db.Sessions.Create(ctx, api.CreateSessionRequest{ProjectID: "other"}, "other")
			testutil.FailErr(t, "create unrelated chat", err)

			write := func(chat *api.Session) uint64 {
				t.Helper()
				handle, err := jobs.StartProgram(ctx, bgprocess.ProgramJobSpec{
					SessionID: chat.ID, ProjectID: chat.ProjectID, CommandLine: "emit",
					Run: func(_ context.Context, out, _ io.Writer) (bgprocess.ProgramJobResult, error) {
						_, err := io.WriteString(out, "progress\n")
						return bgprocess.ProgramJobResult{}, err
					},
				})
				testutil.FailErr(t, "start command", err)
				_, _, err = jobs.Lifecycle.Wait(ctx, chat.ID, handle)
				testutil.FailErr(t, "finish command", err)
				last := lastOutput(jobs, chat.ID)
				if last == 0 {
					t.Fatal("command produced no numbered output")
				}
				return last
			}
			rootEnd, childEnd, keepEnd := write(root), write(child), write(keep)
			finished := bgprocess.WithTerminationReason(ctx, bgprocess.TerminationWorkerCompleted)
			testutil.FailErr(t, "retire finished worker runtime", host.Chats.DisposeRuntime(finished, child.ID))

			remove := func() error {
				if mode == "project" {
					return host.Chats.RetireForProjectDelete(ctx, root.ProjectID, nil)
				}
				return host.Chats.Delete(ctx, root.ID)
			}
			// Fail after runtime disposal, inside the durable tree deletion.
			_, err = db.DB().ExecContext(ctx, "CREATE TRIGGER block_tree BEFORE DELETE ON sessions BEGIN SELECT RAISE(ABORT, 'blocked'); END")
			testutil.FailErr(t, "block tree deletion", err)
			if err := remove(); err == nil {
				t.Fatal("stored deletion unexpectedly succeeded")
			}
			for id, want := range map[string]uint64{root.ID: rootEnd, child.ID: childEnd} {
				_, err := db.Sessions.Get(ctx, id)
				testutil.FailErr(t, "chat survived rollback", err)
				if got := lastOutput(jobs, id); got != want {
					t.Errorf("output position after rollback for %s = %d, want %d", id, got, want)
				}
			}
			if next := write(root); next <= rootEnd {
				t.Errorf("position after retrying work = %d, want above %d", next, rootEnd)
			}

			_, err = db.DB().ExecContext(ctx, "DROP TRIGGER block_tree")
			testutil.FailErr(t, "allow tree deletion", err)
			testutil.FailErr(t, "retry tree deletion", remove())
			for _, id := range []string{root.ID, child.ID} {
				if _, err := db.Sessions.Get(ctx, id); !errors.Is(err, store.ErrSessionNotFound) {
					t.Fatalf("deleted session %s lookup = %v", id, err)
				}
				if len(jobs.Output.Window(id, nil, 0).Placed) != 0 || len(jobs.Output.List(ctx, id)) != 0 {
					t.Errorf("deleted chat %s retained output history or handles", id)
				}
			}
			if got := lastOutput(jobs, keep.ID); got != keepEnd {
				t.Errorf("unrelated output position = %d, want %d", got, keepEnd)
			}
		})
	}
}

// lastOutput is the number of the last output any job of the chat wrote.
func lastOutput(jobs *bgprocess.Registry, chat string) uint64 {
	var last uint64
	for _, end := range jobs.Output.Window(chat, nil, 0).Placed {
		last = max(last, end)
	}
	return last
}
