package watch

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// However one watch is damaged, every other watch hears of what happens, and
// nothing is held for the damaged one.
func TestADamagedWatchKeepsNothingFromTheOthers(t *testing.T) {
	const job, other = "job-ends", "job-asks"
	happenings := map[string]struct {
		condition awaitstore.Condition
		happens   func(*Store, context.Context, string) error
	}{
		"a command ends": {awaitstore.Condition{Kind: ConditionProcessDone}, func(s *Store, ctx context.Context, sessionID string) error {
			_, err := s.RecordProcessCompletion(ctx, sessionID, ProcessCompletionFact{OccurrenceID: "run-1", Handle: "command-1", Outcome: awaitstore.OutcomeSatisfied})
			return err
		}},
		"a worker ends": {awaitstore.Condition{Kind: "next_worker_done"}, func(s *Store, ctx context.Context, sessionID string) error {
			_, err := s.RecordWorkerEvent(ctx, sessionID, WorkerWatchEvent{Kind: "terminal", JobID: job, Outcome: "satisfied", Status: "complete"})
			return err
		}},
		"a scan ends": {awaitstore.Condition{Kind: "scan_done"}, func(s *Store, ctx context.Context, sessionID string) error {
			_, err := s.RecordScanDone(ctx, sessionID, ScanDoneFact{ScanID: "scan-1", Status: "complete"})
			return err
		}},
		"a worker asks": {awaitstore.Condition{Kind: "worker_decision_needed"}, func(s *Store, ctx context.Context, sessionID string) error {
			return s.RecordWorkerDecisions(ctx, sessionID+":builder")
		}},
	}
	for _, damage := range []string{"conditions_json", "authority_json", "cursors_json", "expires_at"} {
		for name, c := range happenings {
			t.Run(name+"/"+damage, func(t *testing.T) {
				store, _, _, owner := openTestWatchStore(t)
				var handles []string
				for i := range 2 {
					registered, err := store.Register(t.Context(), RegisterRequest{
						Owner: owner, InvocationID: fmt.Sprintf("watch-%d", i), Conditions: []awaitstore.Condition{c.condition},
					})
					testutil.FailErr(t, "register a watch", err)
					handles = append(handles, registered.Handle)
				}
				storeDecision(t, store, owner.SessionID, "builder", other, api.WorkerDecisionRequest{Question: "Which one?"})
				_, err := store.db.ExecContext(t.Context(), `UPDATE watch_registrations SET `+damage+` = '"damaged"' WHERE handle = ?`, handles[0])
				testutil.FailErr(t, "damage the first watch", err)

				var told atomic.Int32
				store.RecordOrHold(t.Context(), Happening{Key: name, Session: owner.SessionID, Record: func(ctx context.Context) error {
					told.Add(1)
					return c.happens(store, ctx, owner.SessionID)
				}})
				store.AskAgain(t.Context())
				view, err := store.Inspect(t.Context(), owner, handles[1])
				testutil.FailErr(t, "inspect the other watch", err)
				if view.LatestMatch == nil || told.Load() != 1 {
					t.Fatalf("told %d times, match %+v", told.Load(), view.LatestMatch)
				}
			})
		}
	}
}

// What happens while a pass reads is kept: the pass drops only what it told, and
// the session's next event waits its turn.
func TestAPassKeepsWhatHappensWhileItReads(t *testing.T) {
	store, _, _, _ := openTestWatchStore(t)
	unanswered := errors.New("the store does not answer")
	var refuses atomic.Bool
	refuses.Store(true)
	reads, release := make(chan struct{}), make(chan struct{})
	told := make(chan string, 8)
	happens := func(key, state string) Happening {
		return Happening{Key: key, Session: "session-1", Record: func(context.Context) error {
			if refuses.Load() {
				return unanswered
			}
			if state == "first" {
				close(reads)
				<-release
			}
			told <- key + " " + state
			return nil
		}}
	}
	store.RecordOrHold(t.Context(), happens("command", "first"))
	refuses.Store(false)
	passed := make(chan struct{})
	go func() {
		defer close(passed)
		store.AskAgain(t.Context())
	}()
	testutil.AwaitClosed(t, "the pass reads", reads)
	store.AskAgain(t.Context())
	store.RecordOrHold(t.Context(), happens("command", "second"))
	store.RecordOrHold(t.Context(), happens("worker", "ends"))
	if len(told) != 0 {
		t.Fatalf("%q was told before what came first", <-told)
	}
	close(release)
	testutil.AwaitClosed(t, "the pass ends", passed)
	store.AskAgain(t.Context())
	store.AskAgain(t.Context())
	close(told)
	var order []string
	for one := range told {
		order = append(order, one)
	}
	if fmt.Sprint(order) != "[command first command second worker ends]" {
		t.Fatalf("told %q", order)
	}
}
