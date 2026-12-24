package workerops_test

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
)

// carriedResults settles three changed rounds, so shelving the last carries the
// first two, and returns every result with the list Accounted fills.
func carriedResults(t *testing.T, f *fixture) (results []string, accounted *[]string) {
	t.Helper()
	accounted = new([]string)
	f.svc.Accounted = func(_ string, jobs []string) { *accounted = append(*accounted, jobs...) }
	for i := 1; i <= 3; i++ {
		job := fmt.Sprintf("job-%d", i)
		f.round(t, job, "complete", "checkpoint-"+job)
		results = append(results, "result-"+job)
	}
	return results, accounted
}

func (f *fixture) shelved(t *testing.T) []string {
	t.Helper()
	rows, err := f.db.QueryContext(t.Context(), `SELECT result_id FROM worker_result_dispositions
		WHERE change_state = 'shelved' AND accounted_at IS NOT NULL ORDER BY result_id`)
	testutil.FailErr(t, "read dispositions", err)
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var id string
		testutil.FailErr(t, "scan disposition", rows.Scan(&id))
		out = append(out, id)
	}
	testutil.FailErr(t, "read dispositions", rows.Err())
	return out
}

// A shelve takes effect on the named result and all it carries, or on none.
func TestShelvingIsOneChange(t *testing.T) {
	for refused := range 3 {
		t.Run(fmt.Sprintf("result %d refused", refused+1), func(t *testing.T) {
			f := newFixture(t)
			results, accounted := carriedResults(t, f)
			_, err := f.db.ExecContext(t.Context(), fmt.Sprintf(`CREATE TRIGGER refuse BEFORE INSERT ON worker_result_dispositions
				WHEN NEW.result_id = '%s' BEGIN SELECT RAISE(ABORT, 'refused'); END`, results[refused]))
			testutil.FailErr(t, "create trigger", err)
			shelve := func() error {
				_, err := f.svc.Shelve(t.Context(), f.coord, op("shelve"), results[2], "later")
				return err
			}
			if err := shelve(); err == nil {
				t.Fatal("a refused write was reported as shelved")
			}
			if got := f.shelved(t); len(got) != 0 || len(*accounted) != 0 {
				t.Fatalf("after a refusal: shelved %v, accounted %v", got, *accounted)
			}
			_, err = f.db.ExecContext(t.Context(), `DROP TRIGGER refuse`)
			testutil.FailErr(t, "drop trigger", err)
			testutil.FailErr(t, "shelve again", shelve())
			if got := f.shelved(t); !slices.Equal(got, results) || len(*accounted) != 3 {
				t.Fatalf("shelved %v, accounted %v, want %v", got, *accounted, results)
			}
		})
	}
}

// A planned shelve belongs to the caller's transaction and ends with it.
func TestShelvingFollowsTheCallersTransaction(t *testing.T) {
	errUndo := errors.New("undo")
	for _, outcome := range []error{errUndo, nil} {
		t.Run(fmt.Sprintf("caller returns %v", outcome), func(t *testing.T) {
			f := newFixture(t)
			results, accounted := carriedResults(t, f)
			plan, unlock, err := f.svc.PlanShelving(t.Context(), f.coord, op("shelve"), results[2], "later")
			testutil.FailErr(t, "plan", err)
			err = db.InTx(t.Context(), f.db, db.New(f.db), nil, func(_ *db.Queries, tx *sql.Tx) error {
				d, err := f.svc.ShelveTx(t.Context(), tx, plan)
				if err != nil {
					return err
				}
				if d.ResultID != results[2] || d.ChangeState != workerrecords.ChangeShelved || d.AccountedAt == "" {
					t.Errorf("disposition = %+v", d)
				}
				return outcome
			})
			unlock()
			if !errors.Is(err, outcome) {
				t.Fatalf("transaction = %v, want %v", err, outcome)
			}
			want := results
			if outcome != nil {
				want = nil
			}
			if got := f.shelved(t); !slices.Equal(got, want) || len(*accounted) != 0 {
				t.Fatalf("shelved %v, accounted %v, want %v and nothing announced", got, *accounted, want)
			}
		})
	}
}
