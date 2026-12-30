//go:build !race

package watch

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"testing"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/db"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Whichever step of the store fails and however questions, answers and passes
// follow each other, a watch takes only the question its worker waits on, takes
// it once each time it is asked, and says open only while there is one.
func TestAWatchReportsOnlyTheDecisionItsWorkerWaitsOn(t *testing.T) {
	database := testdbfixture.Open(t, "decisions.db")
	plain := NewStore(database, nil, ProjectRootAuthority(database))
	faults := &testdbfixture.FailOnce{Handle: database}
	store := NewStore(faults, nil, ProjectRootAuthority(faults))
	const askFirst, askSecond, answer, pass = "asks A", "asks B", "is answered", "pass"
	events := []string{askFirst, askSecond, answer, pass}
	var orders [][]string
	for _, first := range events[:2] {
		for _, second := range events {
			for _, third := range events {
				orders = append(orders, []string{first, second, third})
			}
		}
	}
	number := 0
	for _, order := range orders {
		for nth := 0; ; nth++ {
			number++
			parent := fmt.Sprintf("parent-%d", number)
			testdbseed.InsertSession(t, database, parent, testdbseed.DefaultProjectID)
			owner := SessionOwner(parent)
			owner.ProjectID = testdbseed.DefaultProjectID
			watched, err := plain.Register(t.Context(), RegisterRequest{
				Owner: owner, Repeat: true, Conditions: []awaitstore.Condition{{Kind: "worker_decision_needed", Handles: []string{"builder"}}},
			})
			testutil.FailErr(t, "register the watch", err)
			taken := map[string]int{}
			stored, child := "", ""
			faults.ArmAny(nth)
			failed := false
			for at, event := range append(slices.Clone(order), pass) {
				if at == len(order) {
					failed = faults.Fired()
					faults.Disarm()
				}
				switch event {
				case askFirst, askSecond:
					job := parent + ":job"
					req := api.WorkerDecisionRequest{Question: event, Options: []string{"yes", "no"}}
					child = storeDecision(t, plain, parent, "builder", job, req)
					stored = askedOccurrence(t, plain, parent, job)
				case answer:
					testutil.FailErr(t, "answer", sessiondecisions.NewSQL(database).Clear(t.Context(), child))
					stored = ""
				}
				if event == pass {
					store.AskAgain(t.Context())
				} else {
					store.RecordOrHold(t.Context(), Happening{Key: child, Record: func(ctx context.Context) error {
						return store.RecordWorkerDecisions(ctx, child)
					}})
				}
				now := takenOccurrences(t, database, watched.Handle, parent)
				for occurrence, times := range now {
					if taken[occurrence] == 0 && occurrence != stored || times != 1 {
						t.Fatalf("%v with step %d failing: after %q the watch holds %q %d times", order, nth, event, occurrence, times)
					}
				}
				taken = now
			}
			view, err := plain.Inspect(t.Context(), owner, watched.Handle)
			testutil.FailErr(t, "inspect the watch", err)
			if open := view.DecisionStatus["builder"] == decisionStatusOpen; open != (stored != "") || stored != "" && taken[stored] != 1 {
				t.Fatalf("%v with step %d failing: open=%t, stored=%q, taken=%v", order, nth, open, stored, taken)
			}
			if nth > 0 && !failed {
				break
			}
		}
	}
}

// A question that is answered while a watch's grants are checked is not
// recorded, and the one asked after it is.
func TestAnAnswerDuringTheCheckOfAWatchLeavesNothingToTell(t *testing.T) {
	for _, askedAgain := range []bool{false, true} {
		t.Run(fmt.Sprintf("asked again=%t", askedAgain), func(t *testing.T) {
			database := testdbfixture.Open(t, "decisions.db")
			testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
			var meanwhile func()
			store := NewStore(database, nil, func(context.Context, Registration) (bool, AuthorityReason, error) {
				if happens := meanwhile; happens != nil {
					meanwhile = nil
					happens()
				}
				return true, "", nil
			})
			owner := SessionOwner("parent")
			owner.ProjectID = testdbseed.DefaultProjectID
			watched, err := store.Register(t.Context(), RegisterRequest{
				Owner: owner, Repeat: true, Conditions: []awaitstore.Condition{{Kind: "worker_decision_needed", Handles: []string{"builder"}}},
			})
			testutil.FailErr(t, "register the watch", err)
			question := api.WorkerDecisionRequest{Question: "asks", Options: []string{"yes", "no"}}
			child := storeDecision(t, store, "parent", "builder", "job", question)
			want := map[string]int{}
			meanwhile = func() {
				testutil.FailErr(t, "answer", sessiondecisions.NewSQL(database).Clear(t.Context(), child))
				if askedAgain {
					storeDecision(t, store, "parent", "builder", "job", question)
					want[askedOccurrence(t, store, "parent", "job")] = 1
				}
			}
			for range 2 {
				testutil.FailErr(t, "tell the watches", store.RecordWorkerDecisions(t.Context(), child))
			}
			if taken := takenOccurrences(t, database, watched.Handle, "parent"); meanwhile != nil || !maps.Equal(taken, want) {
				t.Fatalf("the watch took %v, want %v", taken, want)
			}
		})
	}
}

func takenOccurrences(t *testing.T, database *db.Store, handle, sessionID string) map[string]int {
	t.Helper()
	rows, err := database.QueryContext(t.Context(), `SELECT m.source_occurrence_id, COUNT(*) FROM watch_matches m
		JOIN watch_registrations r ON r.watch_id = m.watch_id WHERE r.handle = ? AND r.session_id = ? GROUP BY 1`, handle, sessionID)
	testutil.FailErr(t, "read the matches", err)
	defer func() { _ = rows.Close() }()
	taken := map[string]int{}
	for rows.Next() {
		var occurrence string
		var times int
		testutil.FailErr(t, "scan a match", rows.Scan(&occurrence, &times))
		taken[occurrence] = times
	}
	testutil.FailErr(t, "read the matches", rows.Err())
	return taken
}
