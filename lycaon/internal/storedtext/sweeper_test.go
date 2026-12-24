package storedtext

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCopiesAreReadOncePerEvidence(t *testing.T) {
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "root-1", testdbseed.DefaultProjectID)
	_, err := database.ExecContext(t.Context(), `UPDATE sessions SET title = 'about alpha and beta' WHERE id = 'root-1'`)
	testutil.FailErr(t, "name the chat", err)
	sweeper := New(database)
	reads, failing := 0, false
	for _, owner := range Declared().Owners() {
		sweeper.Bind(owner, func(context.Context, Pass) (int, error) {
			if failing {
				return 0, errors.New("refused")
			}
			return 0, nil
		})
	}
	screening := Screening{}
	secret := ""
	err = sweeper.SetScreener(t.Context(), func(context.Context, string, string) Screening {
		out := screening
		out.Redact = func(text string) string {
			reads++
			return strings.ReplaceAll(text, secret, "[masked]")
		}
		return out
	})
	testutil.FailErr(t, "install the screening", err)
	for _, step := range []struct {
		name, secret, lasting, passing string
		failing, fails, reads          bool
		title                          string
	}{
		{name: "first secret", secret: "alpha", lasting: "one", reads: true, title: "about [masked] and beta"},
		{name: "same evidence", secret: "alpha", lasting: "one", title: "about [masked] and beta"},
		{name: "a new secret of this process", secret: "beta", lasting: "one", passing: "two", failing: true, fails: true, reads: true, title: "about [masked] and [masked]"},
		{name: "after a failure", secret: "beta", lasting: "one", passing: "two", reads: true, title: "about [masked] and [masked]"},
		{name: "after success", secret: "beta", lasting: "one", passing: "two", title: "about [masked] and [masked]"},
	} {
		secret, failing, reads = step.secret, step.failing, 0
		screening = Screening{Lasting: step.lasting, Passing: step.passing}
		if _, err := sweeper.Sweep(t.Context(), "root-1", 1); (err != nil) != step.fails {
			t.Fatalf("%s: %v", step.name, err)
		}
		if (reads > 0) != step.reads {
			t.Errorf("%s: read %d texts", step.name, reads)
		}
		if got := texts(t, database, `SELECT title FROM sessions WHERE id = 'root-1'`); !slices.Equal(got, []string{step.title}) {
			t.Errorf("%s: title is %q", step.name, got)
		}
		owed, err := sweeper.Owed(t.Context())
		testutil.FailErr(t, "read owed", err)
		if (len(owed) > 0) != step.fails {
			t.Errorf("%s: owed %q", step.name, owed)
		}
	}
}

func TestScreenJSONKeepsEverythingElse(t *testing.T) {
	raw := `{"b":1.50, "a\"k":["x","say \"alpha\" & go"],"n":12345678901234567890}`
	got := ScreenJSON(raw, func(text string) string { return strings.ReplaceAll(text, "alpha", "*") })
	if want := `{"b":1.50, "a\"k":["x","say \"*\" & go"],"n":12345678901234567890}`; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

// Every table whose rows wait until they have settled is screened by whatever
// statement settles them.
func TestTheWriteThatSettlesARowScreensIt(t *testing.T) {
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "root-1", testdbseed.DefaultProjectID)
	const secret = "alpha"
	err := New(database).SetScreener(t.Context(), func(_ context.Context, projectID, sessionID string) Screening {
		if projectID != testdbseed.DefaultProjectID || sessionID != "root-1" {
			t.Errorf("screened as chat %q of project %q", sessionID, projectID)
		}
		return Screening{Redact: func(text string) string { return strings.ReplaceAll(text, secret, "[masked]") }}
	})
	testutil.FailErr(t, "install the screening", err)
	// The rows hold only what screening needs, not what their tables ask for.
	_, err = database.ExecContext(t.Context(), `PRAGMA foreign_keys = OFF; PRAGMA ignore_check_constraints = ON`)
	testutil.FailErr(t, "relax the store", err)
	settling := 0
	for table, entry := range Declared().Tables {
		for _, rows := range entry.Screened {
			if strings.Contains(rows.Where, "NULL") || (rows.Settled == "") != (rows.Session == "") || (rows.Settled == "") == (rows.Where == "") {
				t.Errorf("%s must name either its rows or the session and time of rows that settle", table)
			}
			if rows.Settled == "" {
				continue
			}
			settling++
			for _, alreadySettled := range []bool{false, true} {
				values := map[string]any{rows.Session: "root-1"}
				for _, column := range rows.Text {
					values[column] = "use " + secret
				}
				for _, column := range rows.JSON {
					values[column] = `{"use":["` + secret + `"]}`
				}
				if alreadySettled {
					values[rows.Settled] = "2026-01-01T00:00:00Z"
				}
				insertRow(t, database, table, values)
				if !alreadySettled {
					_, err := database.ExecContext(t.Context(), `UPDATE "`+table+`" SET "`+rows.Settled+`" = '2026-01-01T00:00:00Z'`)
					testutil.FailErr(t, "settle "+table, err)
				}
				for _, column := range rows.columns() {
					for _, stored := range texts(t, database, `SELECT "`+column+`" FROM "`+table+`"`) {
						if strings.Contains(stored, secret) || !strings.Contains(stored, "[masked]") {
							t.Errorf("%s.%s holds %q (inserted settled: %v)", table, column, stored, alreadySettled)
						}
					}
				}
				_, err := database.ExecContext(t.Context(), `DELETE FROM "`+table+`"`)
				testutil.FailErr(t, "empty "+table, err)
			}
		}
	}
	if settling == 0 {
		t.Fatal("no table declares rows that settle")
	}
}

func insertRow(t *testing.T, database *db.Store, table string, values map[string]any) {
	t.Helper()
	for _, column := range texts(t, database, `SELECT name FROM pragma_table_info(?) WHERE "notnull" = 1 AND dflt_value IS NULL`, table) {
		if _, set := values[column]; !set {
			values[column] = "0"
		}
	}
	columns, args := slices.Sorted(maps.Keys(values)), []any{}
	for _, column := range columns {
		args = append(args, values[column])
	}
	_, err := database.ExecContext(t.Context(), `INSERT INTO "`+table+`" (`+quoted(columns)+`) VALUES (?`+strings.Repeat(", ?", len(columns)-1)+`)`, args...)
	testutil.FailErr(t, "insert into "+table, err)
}
