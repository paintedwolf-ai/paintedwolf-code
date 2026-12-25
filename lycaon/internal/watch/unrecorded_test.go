package watch

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync/atomic"
	"testing"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type watchedHappening struct {
	condition awaitstore.Condition
	happens   func(*Store, context.Context, string) error
}

// watchedHappenings are the events that rest on no folder. The worker that
// ends is job-ends; the one that asks is builder.
func watchedHappenings() map[string]watchedHappening {
	return map[string]watchedHappening{
		"a command ends": {awaitstore.Condition{Kind: ConditionProcessDone}, func(s *Store, ctx context.Context, sessionID string) error {
			_, err := s.RecordProcessCompletion(ctx, sessionID, ProcessCompletionFact{OccurrenceID: "run-1", Handle: "command-1", Outcome: awaitstore.OutcomeSatisfied})
			return err
		}},
		"a worker ends": {awaitstore.Condition{Kind: "next_worker_done"}, func(s *Store, ctx context.Context, sessionID string) error {
			_, err := s.RecordWorkerEvent(ctx, sessionID, WorkerWatchEvent{Kind: "terminal", JobID: "job-ends", Outcome: "satisfied", Status: "complete"})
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
}

// However one watch is damaged, every other watch hears of what happens, and
// nothing is held for the damaged one.
func TestADamagedWatchKeepsNothingFromTheOthers(t *testing.T) {
	for _, damage := range []string{"conditions_json", "authority_json", "cursors_json", "expires_at"} {
		for name, c := range watchedHappenings() {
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
				storeDecision(t, store, owner.SessionID, "builder", "job-asks", api.WorkerDecisionRequest{Question: "Which one?"})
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

// While the folder of one condition cannot be checked, the watch's other
// conditions work, nothing is lost, and the watch says which one sees nothing.
func TestAnUncheckedFolderKeepsNothingFromTheOtherConditions(t *testing.T) {
	for name, c := range watchedHappenings() {
		t.Run(name, func(t *testing.T) {
			store, _, database, owner := openTestWatchStore(t)
			testdbseed.InsertProjectRoot(t, database, owner.ProjectID, t.TempDir())
			auth, err := ProjectAuthority(t.Context(), database, owner.ProjectID)
			testutil.FailErr(t, "read the project's folders", err)
			registered, err := store.Register(t.Context(), RegisterRequest{
				Owner: owner, Authority: auth, Repeat: true, Delivery: DeliveryWake,
				Conditions: []awaitstore.Condition{c.condition, {Kind: "file_change", Root: auth.Roots[0].RootID, Path: "watched.txt"}},
			})
			testutil.FailErr(t, "register the watch", err)
			change := MatchInput{SourceKind: "file_change", OccurrenceID: "change-1", Outcome: awaitstore.OutcomeSatisfied, Evidence: map[string]any{"path": "watched.txt"}}
			_, recorded, err := store.RecordMatch(t.Context(), registered.WatchID, change, nil)
			if err != nil || !recorded {
				t.Fatalf("record the change: %t, %v", recorded, err)
			}
			answers := true
			setTestAuthority(store, func(_ context.Context, reg Registration) (bool, AuthorityReason, error) {
				if answers || !reg.NeedsRootGrant() {
					return true, "", nil
				}
				return false, AuthorityReasonSourceUnavailable, &SourceUncheckedError{Reason: UncheckedReasonGit, Cause: errors.New("git refuses")}
			})
			collect := func(key string) CollectedBatch {
				t.Helper()
				batch, _, err := ReserveCollectBatch(t.Context(), store, owner, inject.WatchDestination{Key: key})
				testutil.FailErr(t, "collect", err)
				return batch
			}

			var shown [][]api.UncheckedWatchCondition
			store.standing.cb.EventPublisher = func(ctx context.Context, tx *sql.Tx, _, projectID, sessionID, watchID, _ string, revision int, _ int64) error {
				event, err := BuildWatchEventTx(ctx, store, tx, projectID, sessionID, watchID, revision)
				if err == nil {
					shown = append(shown, event.Watch.AgentWatch.UncheckedConditions)
				}
				return err
			}
			// The list is told when the answer changes, and only then.
			lists := func(want ...api.UncheckedWatchCondition) {
				t.Helper()
				shown = nil
				store.AskAgain(t.Context())
				store.AskAgain(t.Context())
				if len(shown) != 1 || !slices.Equal(shown[0], want) {
					t.Fatalf("the list was told %+v, want %+v once", shown, want)
				}
			}
			unchecked := []UncheckedCondition{{Kind: "file_change", Reason: UncheckedReasonGit}}

			answers = false
			storeDecision(t, store, owner.SessionID, "builder", "job-asks", api.WorkerDecisionRequest{Question: "Which one?"})
			told := 0
			store.RecordOrHold(t.Context(), Happening{Key: name, Session: owner.SessionID, Record: func(ctx context.Context) error {
				told++
				return c.happens(store, ctx, owner.SessionID)
			}})
			store.AskAgain(t.Context())
			view, err := store.Inspect(t.Context(), owner, registered.Handle)
			testutil.FailErr(t, "inspect the watch", err)
			if told != 1 || view.LatestMatch == nil || view.LatestMatch.SourceKind != c.condition.Kind || view.LatestMatch.Restricted || !slices.Equal(view.UncheckedConditions, unchecked) {
				t.Fatalf("told %d times; the watch says %+v", told, view)
			}
			lists(api.UncheckedWatchCondition{Kind: "file_change", Reason: string(UncheckedReasonGit)})
			wake, _, _, err := prepareAmbientWakeBatch(t.Context(), store, owner.SessionID, store.clock.Now())
			testutil.FailErr(t, "prepare a wake", err)
			testutil.FailErr(t, "give the wake back", releaseAmbientWakeBatch(t.Context(), store, owner.SessionID, wake.DeliveryID))
			for by, batch := range map[string]CollectedBatch{"a wake": wake, "a request": collect("first")} {
				if len(batch.Matches) != 1 || batch.Matches[0].SourceKind != c.condition.Kind || batch.Matches[0].Restricted {
					t.Fatalf("%s took %+v", by, batch.Matches)
				}
			}

			answers = true
			lists()
			held := collect("second")
			if len(held.Matches) != 1 || held.Matches[0].SourceKind != "file_change" || held.Matches[0].Restricted {
				t.Fatalf("the change was not kept: %+v", held.Matches)
			}
			// What a request has taken is told again, without what cannot be checked.
			answers = false
			again := collect("second")
			if len(again.Matches) != 1 || again.Matches[0].Outcome != string(awaitstore.OutcomeUnavailable) || !again.Matches[0].Restricted {
				t.Fatalf("the change was told again as %+v", again.Matches)
			}
			receipt, err := store.Cancel(t.Context(), owner, registered.Handle)
			testutil.FailErr(t, "cancel the watch", err)
			for _, m := range receipt.UnclaimedMatches {
				if m.Restricted != (m.SourceKind == "file_change") {
					t.Fatalf("the final receipt holds %+v", m)
				}
			}
		})
	}
}

// A question that does not decode keeps no other worker's question back, and
// its worker still waits for an answer.
func TestADamagedQuestionKeepsNothingFromTheOthers(t *testing.T) {
	store, _, _, owner := openTestWatchStore(t)
	registered, err := store.Register(t.Context(), RegisterRequest{Owner: owner, Repeat: true, Conditions: []awaitstore.Condition{{Kind: "worker_decision_needed"}}})
	testutil.FailErr(t, "register the watch", err)
	ask := func(worker string) string {
		return storeDecision(t, store, owner.SessionID, worker, "job-"+worker, api.WorkerDecisionRequest{Question: "Which one?"})
	}
	damaged := ask("builder")
	testutil.FailErr(t, "tell the first question", store.RecordWorkerDecisions(t.Context(), damaged))
	_, err = store.db.ExecContext(t.Context(), `UPDATE worker_decisions SET decision_json = '"damaged"' WHERE child_session_id = ?`, damaged)
	testutil.FailErr(t, "damage the first question", err)
	told := 0
	store.RecordOrHold(t.Context(), Happening{Key: "asks", Record: func(ctx context.Context) error {
		told++
		return store.RecordWorkerDecisions(ctx, damaged)
	}})
	other := ask("fixer")
	store.RecordOrHold(t.Context(), Happening{Key: "asks", Record: func(ctx context.Context) error {
		told++
		return store.RecordWorkerDecisions(ctx, other)
	}})
	store.AskAgain(t.Context())
	view, err := store.Inspect(t.Context(), owner, registered.Handle)
	testutil.FailErr(t, "inspect the watch", err)
	want := map[string]string{"builder": decisionStatusOpen, "fixer": decisionStatusOpen}
	if told != 2 || view.PendingMatches != 2 || !maps.Equal(view.DecisionStatus, want) {
		t.Fatalf("told %d times; the watch says %+v", told, view)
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
