package watch

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRegisterSourceLostAtomicSingleTransaction(t *testing.T) {
	overDir := t.TempDir()
	for i := range MaxReconcileFiles + 5 {
		testutil.FailErr(t, "seed overflow file", os.WriteFile(filepath.Join(overDir, fmt.Sprintf("f%05d.txt", i)), []byte("x"), 0o644))
	}

	for _, tc := range []struct {
		name   string
		repeat bool
	}{
		{name: "single", repeat: false},
		{name: "repeating", repeat: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, clock, database, owner := openTestWatchStore(t)
			testdbseed.InsertProjectRootWithID(t, database, testdbseed.DefaultProjectID, "root-over", overDir)
			auth := Authority{
				ProjectDir: overDir,
				Roots:      []WatchRootGrant{{Label: "over", RootID: "root-over", Path: overDir}},
			}

			// Fail the terminal source_lost update inside the registration transaction:
			// Register must return the error and roll back the watch row completely.
			_, err := database.ExecContext(t.Context(), `CREATE TRIGGER fail_source_lost_update
				BEFORE UPDATE ON watch_registrations
				WHEN NEW.terminal_outcome = 'source_lost'
				BEGIN
					SELECT RAISE(ABORT, 'injected source_lost write failure');
				END`)
			testutil.FailErr(t, "install trigger", err)

			_, regErr := store.Register(t.Context(), RegisterRequest{
				Owner:      owner,
				Authority:  auth,
				Repeat:     tc.repeat,
				Conditions: []awaitstore.Condition{{Kind: "file_change", Root: "over", Path: "."}},
			})
			if regErr == nil {
				t.Fatal("expected Register to fail when source_lost write fails")
			}
			var count int
			testutil.FailErr(t, "count watch_registrations after rollback",
				database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM watch_registrations`).Scan(&count))
			if count != 0 {
				t.Fatalf("watch_registrations count after failed write = %d, want 0", count)
			}

			_, err = database.ExecContext(t.Context(), `DROP TRIGGER fail_source_lost_update`)
			testutil.FailErr(t, "drop trigger", err)

			// Successful registration commits terminal source_lost atomically; reopening
			// a fresh Store over the same database must observe terminal source_lost.
			rcpt, err := store.Register(t.Context(), RegisterRequest{
				Owner:      owner,
				Authority:  auth,
				Repeat:     tc.repeat,
				Conditions: []awaitstore.Condition{{Kind: "file_change", Root: "over", Path: "."}},
			})
			testutil.FailErr(t, "register source_lost watch", err)
			if rcpt.State != string(StateTerminal) {
				t.Fatalf("receipt state = %q, want %q", rcpt.State, StateTerminal)
			}

			reopened := NewStore(database, clock, ProjectRootAuthority(database))
			view, err := reopened.Inspect(t.Context(), owner, rcpt.Handle)
			testutil.FailErr(t, "inspect from reopened store", err)
			if view.State != StateTerminal || view.Outcome != OutcomeSourceLost {
				t.Fatalf("reopened watch state/outcome = (%q, %q), want (%q, %q)",
					view.State, view.Outcome, StateTerminal, OutcomeSourceLost)
			}
		})
	}

	t.Run("single_real_match_keeps_completed_when_other_source_lost", func(t *testing.T) {
		store, clock, database, owner := openTestWatchStore(t)
		testdbseed.InsertProjectRootWithID(t, database, testdbseed.DefaultProjectID, "root-over", overDir)
		auth := Authority{
			ProjectDir: overDir,
			Roots:      []WatchRootGrant{{Label: "over", RootID: "root-over", Path: overDir}},
		}
		store.SetProcessLookup(func(_ context.Context, sessionID, handle string) (ProcessCompletionFact, bool, error) {
			if sessionID == owner.SessionID && handle == "cmd-already-done" {
				return ProcessCompletionFact{
					Outcome: awaitstore.OutcomeSatisfied,
					Code:    "0",
					Report:  "completed",
				}, true, nil
			}
			return ProcessCompletionFact{}, false, nil
		})

		rcpt, err := store.Register(t.Context(), RegisterRequest{
			Owner:     owner,
			Authority: auth,
			Repeat:    false,
			Conditions: []awaitstore.Condition{
				{Kind: ConditionProcessDone, Handles: []string{"cmd-already-done"}},
				{Kind: "file_change", Root: "over", Path: "."},
			},
		})
		testutil.FailErr(t, "register single watch with real match and lost sibling source", err)
		if rcpt.State != "matched" {
			t.Fatalf("receipt state = %q, want matched", rcpt.State)
		}

		reopened := NewStore(database, clock, ProjectRootAuthority(database))
		view, err := reopened.Inspect(t.Context(), owner, rcpt.Handle)
		testutil.FailErr(t, "inspect from reopened store", err)
		if view.State != StateTerminal || view.Outcome != OutcomeCompleted {
			t.Fatalf("reopened watch state/outcome = (%q, %q), want (%q, %q)",
				view.State, view.Outcome, StateTerminal, OutcomeCompleted)
		}
	})
}
