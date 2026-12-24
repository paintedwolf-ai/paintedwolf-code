package storedtext

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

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
	sweeper.SetScreener(func(context.Context, string, string) Screening {
		out := screening
		out.Redact = func(text string) string {
			reads++
			return strings.ReplaceAll(text, secret, "[masked]")
		}
		return out
	})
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
