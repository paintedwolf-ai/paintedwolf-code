package storedtext

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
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
	lasting, passing, secret := "", "", ""
	redact := func(context.Context, string, string) func(string) string {
		return func(text string) string {
			reads++
			return strings.ReplaceAll(text, secret, "[masked]")
		}
	}
	err = sweeper.SetScreener(t.Context(), Screener{
		Evidence: func(context.Context, string, string) Evidence { return Evidence{Lasting: lasting, Found: passing} },
		Findings: noFindings{}, Redact: redact, Blank: redact,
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
		lasting, passing = step.lasting, step.passing
		if _, err := sweeper.Sweep(t.Context(), Chat{RootSessionID: "root-1", Generation: 1, Attribute: same}); (err != nil) != step.fails {
			t.Fatalf("%s: %v", step.name, err)
		}
		if (reads > 0) != step.reads {
			t.Errorf("%s: read %d texts", step.name, reads)
		}
		if got := texts(t, database, `SELECT title FROM sessions WHERE id = 'root-1'`); !slices.Equal(got, []string{step.title}) {
			t.Errorf("%s: title is %q", step.name, got)
		}
		owed := texts(t, database, `SELECT session_id FROM stored_text_screenings WHERE screened = ''`)
		if (len(owed) > 0) != step.fails {
			t.Errorf("%s: owed %q", step.name, owed)
		}
	}
}

func same(ctx context.Context, _ string) context.Context { return ctx }

type noFindings struct{}

func (noFindings) Seal(context.Context, string, string) ([]byte, string, error) { return nil, "", nil }
func (noFindings) Open(context.Context, string, []byte) error                   { return nil }

func TestScreenJSONKeepsEverythingElse(t *testing.T) {
	raw := `{"b":1.50, "a\"k":["x","say \"alpha\" & go"],"n":12345678901234567890}`
	got := ScreenJSON(raw, func(text string) string { return strings.ReplaceAll(text, "alpha", "*") })
	if want := `{"b":1.50, "a\"k":["x","say \"*\" & go"],"n":12345678901234567890}`; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

// Every table whose rows the host acts on until they end is screened by
// whatever statement ends them, and by a later one that writes their text.
func TestTheWriteThatEndsARowScreensIt(t *testing.T) {
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "root-1", testdbseed.DefaultProjectID)
	const secret, now = "alpha", "2026-01-01T00:00:00Z"
	prepared := 0
	err := New(database).SetScreener(t.Context(), Screener{Redact: func(_ context.Context, projectID, sessionID string) func(string) string {
		prepared++
		if projectID != testdbseed.DefaultProjectID || sessionID != "root-1" {
			t.Errorf("screened as chat %q of project %q", sessionID, projectID)
		}
		return func(text string) string { return strings.ReplaceAll(text, secret, "[masked]") }
	}})
	testutil.FailErr(t, "install the screening", err)
	exec := func(what, statement string, args ...any) {
		t.Helper()
		_, err := database.ExecContext(t.Context(), statement, args...)
		testutil.FailErr(t, what, err)
	}
	// The rows hold only what screening needs, not what their tables ask for.
	exec("relax the store", `PRAGMA foreign_keys = OFF; PRAGMA ignore_check_constraints = ON`)
	settling, inserted := 0, 0
	insert := func(table string, values map[string]any) {
		t.Helper()
		inserted++
		insertRow(t, database, table, inserted, values)
	}
	for table, entry := range Declared().Tables {
		for _, rows := range entry.Screened {
			ends := len(rows.Settled) > 0
			if strings.Contains(rows.Where, "NULL") || ends != (rows.Session != "") || ends == (rows.Where != "") {
				t.Errorf("%s must name either its rows or the session and time of rows that end", table)
			}
			texted := func() map[string]any {
				values := map[string]any{rows.Session: "root-1"}
				for _, column := range rows.Text {
					values[column] = "use " + secret
				}
				for _, column := range rows.JSON {
					values[column] = `{"use":["` + secret + `"]}`
				}
				return values
			}
			assert := func(when string, open bool) {
				t.Helper()
				for _, column := range rows.columns() {
					for _, stored := range texts(t, database, `SELECT "`+column+`" FROM "`+table+`"`) {
						if strings.Contains(stored, secret) != open || strings.Contains(stored, "[masked]") == open {
							t.Errorf("%s.%s holds %q %s", table, column, stored, when)
						}
					}
				}
			}
			for _, settled := range rows.Settled {
				settling++
				insert(table, texted())
				assert("while it is open", true)
				for column, state := range rows.Open {
					exec("hold "+table, `UPDATE "`+table+`" SET "`+column+`" = ?, "`+settled+`" = ?`, state, now)
					assert("while it is held", true)
					exec("release "+table, `UPDATE "`+table+`" SET "`+column+`" = 'released'`)
					assert("after it was held", false)
					exec("empty "+table, `DELETE FROM "`+table+`"`)
					insert(table, texted())
				}
				holdFindings := func() {
					exec("keep findings", `INSERT INTO stored_text_screenings (session_id, screened, rewriting, found) VALUES ('root-1', 'all', 0, x'01') ON CONFLICT DO UPDATE SET found = x'01'`)
				}
				findingsKept := func(when string, want bool) {
					t.Helper()
					if kept := len(texts(t, database, `SELECT session_id FROM stored_text_screenings WHERE found IS NOT NULL`)) > 0; kept != want {
						t.Errorf("%s: findings are kept: %t %s", table, kept, when)
					}
				}
				holdFindings()
				insert(table, texted())
				exec("remove one open "+table, `DELETE FROM "`+table+`" WHERE rowid = (SELECT max(rowid) FROM "`+table+`")`)
				findingsKept("while a row is open", true)
				before := prepared
				exec("end "+table, `UPDATE "`+table+`" SET "`+settled+`" = ?`, now)
				assert("after "+settled, false)
				if prepared != before+1 {
					t.Errorf("%s prepared the redactor %d times for one row", table, prepared-before)
				}
				findingsKept("after the last open row ended", false)
				holdFindings()
				insert(table, texted())
				exec("remove the open "+table, `DELETE FROM "`+table+`" WHERE "`+settled+`" IS NULL`)
				findingsKept("after the last open row went", false)
				set, args := []string{}, []any{}
				for column, value := range texted() {
					if column == rows.Session {
						continue
					}
					set, args = append(set, `"`+column+`" = ?`), append(args, value)
				}
				exec("write to the ended "+table, `UPDATE "`+table+`" SET `+strings.Join(set, ", "), args...)
				assert("after a later write", false)
				exec("empty "+table, `DELETE FROM "`+table+`"`)
				ended := texted()
				ended[settled] = now
				insert(table, ended)
				assert("when it is stored already ended", false)
				exec("empty "+table, `DELETE FROM "`+table+`"`)
			}
		}
	}
	if settling == 0 {
		t.Fatal("no table declares rows that end")
	}
}

// insertRow fills the other required columns with a number no earlier row had.
func insertRow(t *testing.T, database *db.Store, table string, number int, values map[string]any) {
	t.Helper()
	for _, column := range texts(t, database, `SELECT name FROM pragma_table_info(?) WHERE "notnull" = 1 AND dflt_value IS NULL`, table) {
		if _, set := values[column]; !set {
			values[column] = strconv.Itoa(number)
		}
	}
	columns, args := slices.Sorted(maps.Keys(values)), []any{}
	for _, column := range columns {
		args = append(args, values[column])
	}
	_, err := database.ExecContext(t.Context(), `INSERT INTO "`+table+`" (`+quoted(columns)+`) VALUES (?`+strings.Repeat(", ?", len(columns)-1)+`)`, args...)
	testutil.FailErr(t, "insert into "+table, err)
}
