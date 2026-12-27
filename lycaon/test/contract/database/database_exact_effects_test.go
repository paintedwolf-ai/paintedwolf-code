package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

// refused runs a script that must stop with one delivered refusal.
func (n *namespaceFixture) refused(t *testing.T, script string) command.ProgramOutcome {
	t.Helper()
	raw, err := n.f.Call(t, n.ctx, script)
	testutil.FailErr(t, script, err)
	var out command.ProgramOutcome
	testutil.FailErr(t, "decode", json.Unmarshal([]byte(raw), &out))
	if out.Refusal == nil || out.Refusal.DeliveryFailure != nil || out.Refusal.Feedback == "" {
		t.Fatalf("%s: outcome=%+v refusal=%+v", script, out, out.Refusal)
	}
	return out
}

// An ATTACH address has the same typed refusal however it reaches the
// database: as an argument, on standard input, bound to a parameter or from
// Python, in every mode. An address outside the namespace can never be
// attached; a namespace address may only name nothing in this view.
func TestDatabaseAttachRefusalFollowsTheAddress(t *testing.T) {
	n := newNamespaceFixture(t)
	routes := map[string]string{
		"argument":  `sqlite3 "$db/django.db" "ATTACH '%s' AS p"`,
		"input":     "sqlite3 \"$db/django.db\" <<SQL\nATTACH '%s' AS p;\nSQL",
		"parameter": "sqlite3 \"$db/django.db\" <<SQL\n.parameter set :peer '%s'\nATTACH :peer AS p;\nSQL",
	}
	const guest = "import os, sqlite3\nwith sqlite3.connect(\"$db/django.db\") as c:\n    try:\n        c.execute(%s)\n    except sqlite3.DatabaseError as e:\n        print(e.host_code)\n"
	addresses := []struct {
		operand   string
		unmanaged bool
	}{
		{"other.db", true},
		{filepath.Join(n.f.Dir, "other.db"), true},
		{":memory:", true},
		{"$db", true},
		{"$db/nested/peer.db", true},
		{"$db/djnago.db", false},
		{"$db/.db", false},
		{"@db/djnago.db", false},
		{"@db", true},
		{"@db/nested/peer.db", true},
		{"$db/..", true},
		{"$db/.", true},
		{"$db/", true},
		{"file:other.db", true},
	}
	for _, mode := range []api.SessionMode{api.SessionModeAgent, api.SessionModeAsk} {
		n.setMode(t, mode)
		for _, address := range addresses {
			tokens := map[string]string{}
			for route, script := range routes {
				out := n.refused(t, fmt.Sprintf(script, address.operand))
				if out.CompletedEffects != 0 || (out.Refusal.Details["database_reason"] == string(shell.AttachRefused)) != address.unmanaged || (out.Refusal.Code == policycode.CommandDatabaseNameUnknown.String()) == address.unmanaged {
					t.Errorf("%s %s %s: %+v %v", mode, route, address.operand, out.Refusal, out.Refusal.Details)
				}
				tokens[route] = out.Refusal.Code
			}
			calls := map[string]string{
				"positional": fmt.Sprintf("\"ATTACH DATABASE ? AS p\", (%q,)", address.operand),
				"named":      fmt.Sprintf("\"ATTACH DATABASE :peer AS p\", {\"peer\": %q}", address.operand),
				"literal":    fmt.Sprintf("%q", "ATTACH '"+address.operand+"' AS p"),
			}
			for route, call := range calls {
				out, err := n.invokePython(t, map[string]any{"code": fmt.Sprintf(guest, call)})
				testutil.FailErr(t, route, err)
				if out.Workspace.Refused != 1 {
					t.Errorf("%s %s %s: %+v", mode, route, address.operand, out)
				}
				tokens[route] = strings.TrimSpace(out.Stdout)
			}
			for route, token := range tokens {
				if token != tokens["argument"] {
					t.Errorf("%s %s: %s answered %q, argument answered %q", mode, address.operand, route, token, tokens["argument"])
				}
			}
		}
	}
}

func TestDatabaseStopWithoutSavedChanges(t *testing.T) {
	n := newNamespaceFixture(t)
	for _, tc := range []struct {
		prefix string
		want   api.CommandActivityState
	}{
		{"", api.CommandActivityStateRefused},
		{"SELECT 1; ", api.CommandActivityStateFailed},
		{"BEGIN; ", api.CommandActivityStateFailed},
		{"BEGIN; CREATE TABLE rolled_back(x); ", api.CommandActivityStateFailed},
	} {
		out := n.refused(t, fmt.Sprintf("sqlite3 \"$db/django.db\" \"%sATTACH 'other.db' AS p\"", tc.prefix))
		program, err := n.f.Recorder.LiveActivitySummary(n.ctx, n.f.Session, out.ProgramID)
		testutil.FailErr(t, tc.prefix, err)
		if len(program.Activities) != 1 || program.Activities[0].State != tc.want ||
			program.Activities[0].CompletedEffects != 0 || program.StopCode != out.Refusal.Code {
			t.Errorf("prefix %q: %+v", tc.prefix, program)
		}
	}
}

// A refused address after committed statements reports those commits, the
// generation they reached and where to continue. The names it lists and the
// calls it offers change nothing, so following it cannot repeat a commit.
func TestDatabaseRefusedAddressKeepsTheCommittedPrefix(t *testing.T) {
	n := newNamespaceFixture(t)
	var steps []oar.ResolvedSteps
	oar.ActiveNextStepObservers.Store(t.Name(), oar.NextStepObserver(func(_ *oar.Rule, resolved oar.ResolvedSteps) {
		steps = append(steps, resolved)
	}))
	t.Cleanup(func() { oar.ActiveNextStepObservers.Delete(t.Name()) })
	// Enough earlier generations that the reported one is no other number here.
	seed := `sqlite3 "$db/django.db" "CREATE TABLE kept(i);` + strings.Repeat(" INSERT INTO kept VALUES(0);", 40) + `"`
	if made := callComposedProgram(t, n.f, seed); made.Status != 0 || made.Refusal != nil {
		t.Fatalf("seed %+v", made)
	}
	rows := func() string {
		t.Helper()
		out := callComposedProgram(t, n.f, `sqlite3 -readonly "$db/django.db" "SELECT count(*), sum(i) FROM kept"`)
		if out.Status != 0 {
			t.Fatalf("count %+v", out)
		}
		return strings.TrimSpace(out.Stdout)
	}
	var generation float64
	for i, address := range []string{"$db/djnago.db", "other.db"} {
		steps = nil
		out := n.refused(t, fmt.Sprintf(`sqlite3 "$db/django.db" "INSERT INTO kept VALUES(1); ATTACH '%s' AS p; INSERT INTO kept VALUES(5)"`, address))
		facts := out.Refusal.Details
		reached, _ := facts["database_generation"].(float64)
		if out.CompletedEffects != 1 || facts["database_commits"] != float64(1) || facts["database_resume_line"] != float64(1) || !strings.HasPrefix(quoted(t, facts["database_resume_text"]), "ATTACH '") || reached == 0 || generation != 0 && reached != generation+1 {
			t.Fatalf("%s: prefix %+v %v after generation %v", address, out, facts, generation)
		}
		generation = reached
		for route, read := range map[string]func(context.Context, string, string) (api.CommandProgramReceipt, error){
			"live":   n.f.Recorder.LiveActivitySummary,
			"reload": invocation.NewSQLRecorder(n.f.Database).ActivitySummary,
		} {
			program, err := read(n.ctx, n.f.Session, out.ProgramID)
			testutil.FailErr(t, route, err)
			if program.State != api.CommandProgramStateFailed || program.StopCode != out.Refusal.Code ||
				len(program.Activities) != 1 || program.Activities[0].State != api.CommandActivityStateFailed ||
				program.Activities[0].CompletedEffects != 1 {
				t.Errorf("%s: stopped after saving: %+v", route, program)
			}
		}
		if feedback := out.Refusal.Feedback; !strings.Contains(feedback, fmt.Sprint(int64(reached))) || !strings.Contains(feedback, workspace.QuotedOperand("db", "django.db")) {
			t.Errorf("%s: generation %v or listed names missing from %q", address, reached, feedback)
		}
		want := fmt.Sprintf("%d|%d", 41+i, 1+i)
		if got := rows(); got != want {
			t.Fatalf("%s: saved rows %q, want %q", address, got, want)
		}
		if len(steps) != 1 || steps[0].Err != nil {
			t.Fatalf("%s: steps %+v", address, steps)
		}
		for _, call := range steps[0].Calls {
			n.runOffered(t, call)
		}
		if got := rows(); got != want {
			t.Fatalf("%s: offered calls changed saved rows to %q, want %q", address, got, want)
		}
	}
}

// A route that cannot read what it needs says so. It never takes the failed
// read for a wrong name, a lost permission or a chat without databases, and a
// route that needs nothing of what failed answers as before. Python and the
// command give the same question the same answer.
func TestDatabaseRoutesReportAFailedOpen(t *testing.T) {
	n := newNamespaceFixture(t)
	for _, name := range []string{"django", "peer"} {
		if made := callComposedProgram(t, n.f, `sqlite3 "$db/`+name+`.db" "CREATE TABLE kept(i)"`); made.Status != 0 {
			t.Fatalf("seed %+v", made)
		}
	}
	private, err := n.folders.DatabasePath("abcdefghij")
	testutil.FailErr(t, "private directory", err)
	ledger, err := sql.Open("sqlite", filepath.Join(private, "bindings.sqlite"))
	testutil.FailErr(t, "open ledger", err)
	t.Cleanup(func() { testutil.FailErr(t, "close ledger", ledger.Close()) })
	rename := func(from, to string) {
		t.Helper()
		_, err := ledger.ExecContext(context.Background(), `ALTER TABLE "`+from+`" RENAME TO "`+to+`"`)
		testutil.FailErr(t, "rename "+from, err)
	}
	// A failure is a code and the reason that names its cause.
	type failure struct {
		code   string
		reason shell.ErrorKind
	}
	unreadable := failure{policycode.CommandDatabaseStateUnverified.String(), shell.Unreadable}
	busy := failure{policycode.CommandDatabaseStopped.String(), shell.Busy}
	type answer struct {
		text   string
		failed failure
	}
	routes := map[string]func() answer{}
	for route, read := range map[string][2]string{"python": {"django", "SELECT count(*) FROM kept"}, "python peer": {"peer", "SELECT count(*) FROM kept"}, "python records": {"records", "SELECT 7"}} {
		routes[route] = func() answer {
			out, err := n.invokePython(t, map[string]any{"code": "import sqlite3\ntry:\n    with sqlite3.connect(\"$db/" + read[0] + ".db\") as c:\n        print(c.execute(\"" + read[1] + "\").fetchone()[0])\nexcept sqlite3.DatabaseError as e:\n    print(e.host_code, str(e), sep=\"\\n\")\n"})
			testutil.FailErr(t, "python", err)
			for _, failed := range []failure{unreadable, busy} {
				cause := guidance.ReasonCause(failed.code, map[string]any{"database_reason": string(failed.reason)})
				if cause != "" && out.Stdout == failed.code+"\n"+cause+"\n" {
					return answer{out.Stdout, failed}
				}
			}
			return answer{text: out.Stdout}
		}
	}
	for route, script := range map[string]string{
		"query":      `sqlite3 "$db/django.db" "SELECT count(*) FROM kept"`,
		"records":    `sqlite3 "$db/records.db" "SELECT 7"`,
		"read-only":  `sqlite3 -readonly "$db/django.db" "SELECT count(*) FROM kept"`,
		"peer":       `sqlite3 -readonly "$db/peer.db" "SELECT count(*) FROM kept"`,
		"attach":     `sqlite3 "$db/django.db" "ATTACH '$db/peer.db' AS p; SELECT count(*) FROM kept"`,
		"list":       `ls "$db"`,
		"file":       `cat "$db/django.db"`,
		"other name": `sqlite3 "$db/unlisted.db" .tables`,
	} {
		routes[route] = func() answer {
			raw, err := n.f.Call(t, n.ctx, script)
			testutil.FailErr(t, route, err)
			var out command.ProgramOutcome
			testutil.FailErr(t, "decode", json.Unmarshal([]byte(raw), &out))
			if out.Refusal == nil {
				return answer{text: out.Stdout}
			}
			for _, failed := range []failure{unreadable, busy} {
				if out.Refusal.Code == failed.code && out.Refusal.Details["database_reason"] == string(failed.reason) && out.CompletedEffects == 0 {
					return answer{out.Refusal.Code, failed}
				}
			}
			return answer{text: out.Refusal.Code}
		}
	}
	healthy := map[string]answer{}
	for route, ask := range routes {
		if healthy[route] = ask(); healthy[route].failed != (failure{}) || healthy[route].text == "" {
			t.Fatalf("healthy %s = %+v", route, healthy[route])
		}
	}
	rows, err := ledger.QueryContext(t.Context(), "SELECT name FROM sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite_%'")
	testutil.FailErr(t, "list ledger", err)
	defer func() { _ = rows.Close() }()
	type fault struct {
		name    string
		failure failure
		// closes are the databases the fault concerns, by their command routes.
		closes     []string
		start, end func()
	}
	queries := db.New(n.f.Database)
	faults := []fault{{"the chat's records", unreadable, nil, func() {
		n.recordsFault = errors.New("worker lineage unread")
	}, func() { n.recordsFault = nil }}, {"a project that is not being moved", busy, []string{"read-only", "peer"}, func() {
		testutil.FailErr(t, "start move", queries.CreateProjectPromotion(t.Context(), db.CreateProjectPromotionParams{
			ProjectID: testdbseed.DefaultProjectID, RootID: "django", SourcePath: n.f.Dir, DestinationPath: "/moved", StagePath: "/stage",
			ReservationPath: "/reservation", CreatedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z",
		}))
	}, func() {
		_, err := n.f.Database.ExecContext(t.Context(), "DELETE FROM project_promotions")
		testutil.FailErr(t, "end move", err)
	}}, {"a second folder that can be checked", unreadable, []string{"peer"}, func() {
		// A link that leads to itself keeps the folder from being read.
		testutil.FailErr(t, "set the folder aside", os.Rename(n.peer, n.peer+"_moved"))
		testutil.FailErr(t, "loop", os.Symlink(n.peer, n.peer))
	}, func() {
		testutil.FailErr(t, "remove the loop", os.Remove(n.peer))
		testutil.FailErr(t, "bring the folder back", os.Rename(n.peer+"_moved", n.peer))
	}}, {"the database folder", unreadable, nil, func() {
		testutil.FailErr(t, "move folder", os.Rename(private, private+"_moved"))
		testutil.FailErr(t, "replace folder", os.Mkdir(private, 0o700))
	}, func() {
		testutil.FailErr(t, "remove replacement", os.RemoveAll(private))
		testutil.FailErr(t, "return folder", os.Rename(private+"_moved", private))
	}}}
	for rows.Next() {
		var name string
		testutil.FailErr(t, "scan ledger", rows.Scan(&name))
		faults = append(faults, fault{name, unreadable, nil, func() { rename(name, name+"_moved") }, func() { rename(name+"_moved", name) }})
	}
	testutil.FailErr(t, "read ledger", errors.Join(rows.Err(), rows.Close()))
	reached := map[string]bool{}
	for _, fault := range faults {
		fault.start()
		answers := map[string]answer{}
		for route, ask := range routes {
			got := ask()
			answers[route] = got
			failed := got.failed == fault.failure
			reached[route] = reached[route] || failed
			if !failed && got != healthy[route] {
				t.Errorf("%s without %s: %+v, want %+v or %+v", route, fault.name, got, healthy[route], fault.failure)
			}
		}
		for python, asked := range map[string]string{"python": "read-only", "python peer": "peer", "python records": "records"} {
			if answers[python].failed != answers[asked].failed {
				t.Errorf("without %s %s says %+v and the command %+v", fault.name, python, answers[python], answers[asked])
			}
			if want := map[bool]failure{true: fault.failure}[slices.Contains(fault.closes, asked)]; fault.closes != nil && answers[asked].failed != want {
				t.Errorf("without %s %s says %+v, want %+v", fault.name, asked, answers[asked], want)
			}
		}
		fault.end()
		for route, ask := range routes {
			if got := ask(); got != healthy[route] {
				t.Errorf("%s after %s came back: %+v, want %+v", route, fault.name, got, healthy[route])
			}
		}
	}
	for route := range routes {
		if !reached[route] {
			t.Errorf("no failed read reached %s", route)
		}
	}
}
