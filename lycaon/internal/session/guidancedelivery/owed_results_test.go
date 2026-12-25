package guidancedelivery

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// An opening gives each worker one entry, for its latest round, and accounts
// for every row exactly once.
func TestOwedEntriesCoverEveryRowOnce(t *testing.T) {
	for seed := uint64(1); seed <= 200; seed++ {
		rng := rand.New(rand.NewPCG(seed, seed^0x5bd1e995))
		var rows []OwedRow
		latest := map[string]int64{}
		standings := map[string]workerstate.ResultStanding{}
		for i := range 1 + rng.IntN(12) {
			row := OwedRow{Row: owedresults.Row{Occurrence: owedresults.Occurrence{Kind: owedresults.KindScan, SourceID: fmt.Sprintf("scan-%d", i)}}}
			if rng.IntN(4) > 0 {
				row.Kind, row.SourceID = owedresults.KindWorkerResult, fmt.Sprintf("job-%d", i)
				row.WorkerID, row.Round = fmt.Sprintf("worker-%d", rng.IntN(3)), int64(i+1)
				latest[row.WorkerID] = max(latest[row.WorkerID], row.Round)
				standing := workerstate.ResultStanding(row.SourceID)
				standings[row.SourceID] = standing
				row.StandingState = workeroutcomes.JobStanding{Kind: workeroutcomes.StandingKnown, Standing: standing}
			}
			rows = append(rows, row)
		}
		rng.Shuffle(len(rows), func(i, j int) { rows[i], rows[j] = rows[j], rows[i] })

		covered := map[owedresults.Occurrence]int{}
		workers := map[string]bool{}
		for _, entry := range owedEntries(rows) {
			for _, occurrence := range entry.covers {
				covered[occurrence]++
			}
			if entry.WorkerID == "" {
				continue
			}
			if workers[entry.WorkerID] || entry.Round != latest[entry.WorkerID] {
				t.Fatalf("seed %d: entry %+v, latest rounds %v, workers already shown %v", seed, entry, latest, workers)
			}
			workers[entry.WorkerID] = true
			if entry.Standing != standings[entry.SourceID] {
				t.Fatalf("seed %d: entry %+v carries another job's standing", seed, entry)
			}
			if len(entry.EarlierRounds) != len(entry.covers)-1 {
				t.Fatalf("seed %d: %d covered rounds name %v as earlier", seed, len(entry.covers), entry.EarlierRounds)
			}
		}
		for _, row := range rows {
			if covered[row.Occurrence] != 1 {
				t.Fatalf("seed %d: %+v covered %d times", seed, row.Occurrence, covered[row.Occurrence])
			}
		}
	}
}

// A gone worker job closes and an unreadable round stays owed and is reported,
// while readable rounds of the same worker and scans beside them are delivered.
func TestDeliverOwedSkipsGoneAndUnreadableWorkerRounds(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database := testdbfixture.Open(t, "deliver_owed.db")
	testdbseed.InsertSession(t, database, "session", testdbseed.DefaultProjectID)
	_, err := database.ExecContext(ctx, `
		INSERT INTO sessions (id, project_id, owner_person_id, posture, status, created_at, activity_at, updated_at, parent_session_id, root_session_id, mode, started)
		SELECT 'child-1', project_id, owner_person_id, posture, 'idle', created_at, activity_at, updated_at, id, id, NULL, 0
		FROM sessions WHERE id = 'session'`)
	testutil.FailErr(t, "insert child session", err)
	testdbseed.InsertWorkerJob(t, database, "job-good", "child-1")
	testdbseed.InsertWorkerJob(t, database, "job-bad", "child-1")
	_, err = database.ExecContext(ctx, `UPDATE worker_jobs SET parent_session_id = 'session', status = 'complete', result_json = '{}' WHERE id IN ('job-good', 'job-bad')`)
	testutil.FailErr(t, "mark jobs", err)
	testdbseed.InsertWorkerRound(t, database, "job-good")
	testdbseed.InsertWorkerRound(t, database, "job-bad")
	_, err = database.ExecContext(ctx, `UPDATE worker_rounds SET settled_at = '2026-01-01T00:00:02Z' WHERE job_id = 'job-good'`)
	testutil.FailErr(t, "settle good round", err)

	tx, err := database.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin", err)
	for _, occ := range []owedresults.Occurrence{
		{Kind: owedresults.KindWorkerResult, SourceID: "job-gone", Attempt: 1},
		{Kind: owedresults.KindWorkerResult, SourceID: "job-good", Attempt: 1},
		{Kind: owedresults.KindWorkerResult, SourceID: "job-bad", Attempt: 1},
		{Kind: owedresults.KindScan, SourceID: "scan-ok", Attempt: 0},
	} {
		testutil.FailErr(t, "open "+occ.SourceID, owedresults.OpenTx(ctx, tx, "session", occ, time.Now().UTC()))
	}
	testutil.FailErr(t, "commit", tx.Commit())

	var presented []string
	presenterStop := errors.New("presenter stop")
	svc, _ := newRenderContextErrorHarness(t,
		stubSessions{sess: &api.Session{ID: "session", ProjectID: testdbseed.DefaultProjectID}},
		stubTranscriptStore{},
		stubFrameSource{},
		nil,
	)
	svc.SetOwedResults(database)
	svc.PresentOwed(owedresults.KindWorkerResult, func(_ context.Context, _ string, entry OwedEntry) (OwedNotice, error) {
		presented = append(presented, entry.SourceID)
		return OwedNotice{}, presenterStop
	})
	svc.PresentOwed(owedresults.KindScan, func(_ context.Context, _ string, entry OwedEntry) (OwedNotice, error) {
		presented = append(presented, entry.SourceID)
		return OwedNotice{}, presenterStop
	})
	err = svc.deliverOwed(ctx, "session", nil)
	if !errors.Is(err, workeroutcomes.ErrResultStandingUnknown) {
		t.Fatalf("deliverOwed err = %v, want ErrResultStandingUnknown", err)
	}
	slices.Sort(presented)
	if !slices.Equal(presented, []string{"job-good", "scan-ok"}) {
		t.Fatalf("presented = %v, want [job-good scan-ok]", presented)
	}
	var closedBy string
	testutil.FailErr(t, "read gone row", database.QueryRowContext(ctx,
		`SELECT closed_by FROM owed_results WHERE source_id = 'job-gone'`).Scan(&closedBy))
	if closedBy != string(owedresults.ClosedBySourceGone) {
		t.Fatalf("job-gone closed_by = %q, want %q", closedBy, owedresults.ClosedBySourceGone)
	}
	open, err := owedresults.Open(ctx, database, "session")
	testutil.FailErr(t, "open rows", err)
	var openIDs []string
	for _, row := range open {
		openIDs = append(openIDs, row.SourceID)
	}
	if !slices.Contains(openIDs, "job-bad") || slices.Contains(openIDs, "job-gone") {
		t.Fatalf("open rows = %v, want job-bad open and job-gone closed", openIDs)
	}
}
