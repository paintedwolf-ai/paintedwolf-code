package coordinatorcontrol

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/session/guidancedelivery"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A result whose source is gone is no longer owed. One whose source could not
// be read stays owed and is reported, and neither hides the results beside it.
func TestALostSourceDoesNotHideOtherResults(t *testing.T) {
	unreadable := errors.New("disk")
	sources := map[string]func() (*api.CodeScan, error){
		"gone":       func() (*api.CodeScan, error) { return nil, nil },
		"unreadable": func() (*api.CodeScan, error) { return nil, unreadable },
		"there": func() (*api.CodeScan, error) {
			return &api.CodeScan{ID: "there", Status: api.CodeScanStatusComplete, Trigger: api.ScanTriggerScanPack}, nil
		},
	}
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "session", testdbseed.DefaultProjectID)
	tx, err := database.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin", err)
	defer func() { _ = tx.Rollback() }()
	for id := range sources {
		testutil.FailErr(t, "owe "+id, owedresults.OpenTx(t.Context(), tx, "session",
			owedresults.Occurrence{Kind: owedresults.KindScan, SourceID: id}, time.Now()))
	}
	testutil.FailErr(t, "commit", tx.Commit())
	guidance := guidancedelivery.New(nil, nil, nil, nil, nil, nil)
	guidance.SetOwedResults(database)
	owed := &Owed{Guidance: guidance, Scan: func(_ context.Context, id string) (*api.CodeScan, error) { return sources[id]() }}
	owed.Bind()

	listed, err := owed.List(t.Context(), "session")
	if !errors.Is(err, unreadable) || errors.Is(err, owedresults.ErrSourceGone) {
		t.Errorf("listing reported %v, want only the failed read", err)
	}
	if len(listed) != 1 || listed[0].Subject != "there" || !listed[0].StartsTurn {
		t.Errorf("listed %+v, want the result that is there", listed)
	}
	rows, err := owedresults.Open(t.Context(), database, "session")
	testutil.FailErr(t, "read what is still owed", err)
	if len(rows) != 2 || rows[0].SourceID == "gone" || rows[1].SourceID == "gone" {
		t.Errorf("still owed: %+v", rows)
	}
	var closedBy string
	testutil.FailErr(t, "read why the row closed", database.QueryRowContext(t.Context(),
		`SELECT closed_by FROM owed_results WHERE source_id = 'gone' AND closed_ref IS NULL`).Scan(&closedBy))
	if closedBy != string(owedresults.ClosedBySourceGone) {
		t.Errorf("the row of the lost source closed by %q", closedBy)
	}
}

// A gone or unreadable worker result does not hide scans or readable rounds of
// the same worker when listing owed results.
func TestOwedListPerRowWorkerStandings(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database := testdbfixture.Open(t, "owed_worker_standings.db")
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
	_, err = database.ExecContext(ctx, `UPDATE worker_rounds SET settled_at = '2026-01-01T00:00:02Z', legacy_folder_holders = 0 WHERE job_id = 'job-good'`)
	testutil.FailErr(t, "settle good round", err)
	testdbseed.InsertWorkerRound(t, database, "job-bad")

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

	guidance := guidancedelivery.New(nil, nil, nil, nil, nil, nil)
	guidance.SetOwedResults(database)
	owed := &Owed{
		Guidance: guidance,
		Task: func(_ context.Context, id string) (*api.WorkerTask, bool, error) {
			if id == "job-good" {
				return &api.WorkerTask{ID: id, Status: api.WorkerStatusComplete}, true, nil
			}
			return nil, false, nil
		},
		Scan: func(_ context.Context, id string) (*api.CodeScan, error) {
			if id == "scan-ok" {
				return &api.CodeScan{ID: id, Status: api.CodeScanStatusComplete, Trigger: api.ScanTriggerScanPack}, nil
			}
			return nil, nil
		},
	}
	owed.Bind()

	listed, err := owed.List(ctx, "session")
	if !errors.Is(err, workeroutcomes.ErrResultStandingUnknown) {
		t.Fatalf("List error = %v, want ErrResultStandingUnknown", err)
	}
	var subjects []string
	for _, item := range listed {
		subjects = append(subjects, item.Subject)
	}
	slices.Sort(subjects)
	if !slices.Equal(subjects, []string{"job-good", "scan-ok"}) {
		t.Fatalf("listed subjects = %v, want [job-good scan-ok]", subjects)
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
