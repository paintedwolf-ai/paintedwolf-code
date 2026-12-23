package owedresults_test

import (
	"database/sql"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Every end of a command is owed once, for its own attempt, if and only if the
// transaction recording it commits.
func TestCommandEndIsOwedOncePerAttempt(t *testing.T) {
	const session, handle = "session", "cmd-1"
	type end struct {
		attempt    int64
		startsTurn bool
		rollback   bool
	}
	for name, tc := range map[string]struct {
		ends []end
		// want lists the attempts owed; starts says whether the boot check asks.
		want   []int64
		starts bool
	}{
		"same end recorded twice": {ends: []end{{attempt: 1, startsTurn: true}, {attempt: 1, startsTurn: true}}, want: []int64{1}, starts: true},
		"resumed command":         {ends: []end{{attempt: 1, startsTurn: true}, {attempt: 2, startsTurn: true}}, want: []int64{1, 2}, starts: true},
		"rolled back":             {ends: []end{{attempt: 1, startsTurn: true, rollback: true}}},
		"end that starts no turn": {ends: []end{{attempt: 1}}, want: []int64{1}},
		"repeat keeps the first":  {ends: []end{{attempt: 1}, {attempt: 1, startsTurn: true}}, want: []int64{1}},
		"later attempt may start": {ends: []end{{attempt: 1}, {attempt: 2, startsTurn: true}}, want: []int64{1, 2}, starts: true},
	} {
		t.Run(name, func(t *testing.T) {
			database := testdbfixture.Open(t, "owed_process.db")
			testdbseed.InsertSession(t, database, session, testdbseed.DefaultProjectID)
			for i, end := range tc.ends {
				rolledBack := errors.New("rolled back")
				err := db.InTx(t.Context(), database, db.New(database), nil, func(_ *db.Queries, tx *sql.Tx) error {
					at := time.Date(2026, 12, 23, 10, i, 0, 0, time.UTC)
					if err := owedresults.OpenProcessTx(t.Context(), tx, session, handle, end.attempt, end.startsTurn, at); err != nil {
						return err
					}
					if end.rollback {
						return rolledBack
					}
					return nil
				})
				if end.rollback != errors.Is(err, rolledBack) || (!end.rollback && err != nil) {
					t.Fatalf("record end %+v: %v", end, err)
				}
			}
			rows, err := owedresults.Open(t.Context(), database, session)
			testutil.FailErr(t, "list owed results", err)
			var got []int64
			for _, row := range rows {
				if row.Kind != owedresults.KindProcess || row.SourceID != handle {
					t.Fatalf("unexpected row %+v", row)
				}
				got = append(got, row.Attempt)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("owed attempts = %v, want %v", got, tc.want)
			}
			asked, err := owedresults.SessionsToAsk(t.Context(), database)
			testutil.FailErr(t, "list sessions to ask", err)
			if slices.Contains(asked, session) != tc.starts {
				t.Fatalf("sessions to ask = %v, want session listed: %v", asked, tc.starts)
			}
		})
	}
}
