package coordinatorcontrol

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/session/guidancedelivery"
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
