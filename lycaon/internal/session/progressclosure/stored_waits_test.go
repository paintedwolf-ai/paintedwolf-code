package progressclosure_test

import (
	"database/sql"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/owedresults/owedtest"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/session/progressclosure"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// modelResult is what the history of one finish says about it.
type modelResult struct {
	job, handle string
	waits       bool
	shown       bool
}

// Whatever happens in whatever order, and however often the engine starts anew,
// a checklist waits for exactly the finished results that came while it had an
// open step and that nobody has accounted for.
func TestAChecklistWaitsForWhatItsHistorySays(t *testing.T) {
	statuses := []api.WorkerStatus{
		api.WorkerStatusComplete, api.WorkerStatusComplete, api.WorkerStatusComplete, api.WorkerStatusFailed, api.WorkerStatusCanceled,
	}
	for seed := range uint64(12) {
		t.Run(fmt.Sprint("seed ", seed), func(t *testing.T) {
			random := rand.New(rand.NewPCG(seed, 20))
			path := filepath.Join(t.TempDir(), "checklist.db")
			var database *db.Store
			var plan *progress.SQLStore
			var closure *progressclosure.Service
			start := func() {
				database = testdbfixture.OpenPath(t, path)
				plan = progress.NewSQLStore(database, sessionstore.NewSQL(database))
				closure = progressclosure.New(workerrecords.New(database))
			}
			start()
			testdbseed.InsertWorkflowRun(t, database, "run", "session", testdbseed.DefaultProjectID)
			testdbseed.InsertWorkflowRun(t, database, "run-other", "other", testdbseed.DefaultProjectID)

			var model []*modelResult
			open, planned := false, false
			var trace []string
			check := func() {
				t.Helper()
				var waiting, shown []string
				for _, result := range model {
					if result.waits {
						waiting = append(waiting, result.handle)
						if result.shown {
							shown = append(shown, result.handle)
						}
					}
				}
				slices.Sort(waiting)
				slices.Sort(shown)
				gotWaiting, err := closure.Reconciliation(t.Context(), "session")
				testutil.FailErr(t, "read what the checklist waits for", err)
				gotShown, err := closure.Shown(t.Context(), "session")
				testutil.FailErr(t, "read what of it was shown", err)
				if !slices.Equal(handles(gotWaiting), waiting) || !slices.Equal(handles(gotShown), shown) {
					t.Fatalf("after %v the checklist waits for %v (shown %v), want %v (shown %v)",
						trace, handles(gotWaiting), handles(gotShown), waiting, shown)
				}
			}
			pick := func(keep func(*modelResult) bool) *modelResult {
				var some []*modelResult
				for _, result := range model {
					if keep(result) {
						some = append(some, result)
					}
				}
				if len(some) == 0 {
					return nil
				}
				return some[random.IntN(len(some))]
			}
			for step := range 40 {
				switch action := random.IntN(9); action {
				case 0, 1, 2:
					status := statuses[random.IntN(len(statuses))]
					job := fmt.Sprint("job-", step)
					done := owedtest.FinishAs(t, database, "session", fmt.Sprint("worker-", random.IntN(3)), job, status)
					model = append(model, &modelResult{job: job, handle: done.Handle, waits: open && status == api.WorkerStatusComplete})
					trace = append(trace, fmt.Sprintf("%s %s", done.Handle, status))
				case 3:
					if result := pick(func(r *modelResult) bool { return !r.shown }); result != nil {
						owedtest.Show(t, database, "session", fmt.Sprint("message-", step), result.job)
						result.shown = true
						trace = append(trace, "show "+result.handle)
					}
				case 4:
					if result := pick(func(*modelResult) bool { return true }); result != nil {
						_, err := plan.Apply(t.Context(), "session", progress.Mutation{AcknowledgeResults: []string{result.handle}}, progress.ApplyOptions{Reconciler: closure})
						testutil.FailErr(t, "account for "+result.handle, err)
						result.waits = false
						trace = append(trace, "account "+result.handle)
					}
				case 5:
					testutil.FailErr(t, "stop the engine", database.Close())
					start()
					trace = append(trace, "restart")
				case 6, 7:
					// A first checklist has an open step.
					open, planned = action == 6 || !planned, true
					state := map[bool]string{true: "pending", false: "done"}[open]
					progresstest.SeedRows(t, plan, "session", progress.RowSpec{Label: fmt.Sprint("step ", step), State: state})
					trace = append(trace, "checklist "+state)
				case 8:
					if random.IntN(4) == 0 {
						rewindPastNothing(t, database)
						for _, result := range model {
							result.waits = false
						}
						trace = append(trace, "rewind")
						break
					}
					// Another session's finishes are not this one's to wait for.
					owedtest.Finish(t, database, "other", "other", fmt.Sprint("other-", step))
				}
				check()
			}
		})
	}
}

// rewindPastNothing clears the checklist as a rewind does, from a point behind
// every stored message.
func rewindPastNothing(t *testing.T, database *db.Store) {
	t.Helper()
	tx, err := database.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin", err)
	defer func(tx *sql.Tx) { _ = tx.Rollback() }(tx)
	testutil.FailErr(t, "rewind", owedresults.ReopenForRewindTx(t.Context(), tx, "session", 1_000_000))
	testutil.FailErr(t, "commit", tx.Commit())
}

// Results that cannot be read are an error, never an empty list.
func TestAnUnreadableChecklistIsNotAnEmptyOne(t *testing.T) {
	f := newAckFixture(t)
	f.seedRows(t, progress.RowSpec{Label: "Deliver"})
	f.seedWorkerResult(t, "session", "fixer", "job-1")
	_, err := f.sqlDB.ExecContext(t.Context(), `ALTER TABLE owed_results RENAME TO lost_results`)
	testutil.FailErr(t, "lose the table", err)
	if waiting, err := f.closure.Reconciliation(t.Context(), "session"); err == nil {
		t.Fatalf("read %+v", waiting)
	}
	if shown, err := f.closure.Shown(t.Context(), "session"); err == nil {
		t.Fatalf("read %+v", shown)
	}
}
