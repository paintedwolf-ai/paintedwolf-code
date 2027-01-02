package commands

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (s *commandProgramSession) plan(t *testing.T) []string {
	t.Helper()
	return s.column(t, `SELECT item_id || ' ' || state || ' ' || label FROM session_progress_items WHERE session_id = ? ORDER BY ord`)
}

const (
	seededPlan = "p1 pending wiring test plan"
	editsPlan  = `UPDATE plan SET state = 'done' WHERE id = 1; INSERT INTO plan(label) VALUES ('check the notes');
INSERT INTO plan_checks(plan_id, kind, artifact_kind, artifact_identity, artifact_version, selector, expected)
	SELECT id, 'suite', 'source_tree', 'tree', '1', './...', 'pass' FROM plan WHERE label = 'check the notes'; `
	readsPlan = `SELECT p.id, p.state, c.decision, c.reason FROM plan p LEFT JOIN plan_checks c ON c.plan_id = p.id ORDER BY p.id`
)

func recordsProgram(sql string) string { return `sqlite3 "$db/records.db" "` + sql + `"` }

// One transaction changes the plan and its checks, the program reads them back
// before and after the commit, and the app's plan is the same one. An
// acknowledgement of no known result beside them refuses all of it. Ask mode
// may write a plan, which still needs a workflow.
func TestAProgramEditsThePlanInOneCommit(t *testing.T) {
	p := newProgramHost(t)
	const read = "1|done||\n2|pending|unverified|awaiting_receipt\n"
	edited := []string{"p1 done wiring test plan", "p2 pending check the notes"}
	for _, c := range []struct {
		name, program string
		request       wire.CreateSessionRequest
		plan          []string
		stdout, code  string
	}{
		{name: "committed", program: recordsProgram("BEGIN; " + editsPlan + readsPlan + "; COMMIT; " + readsPlan), plan: edited, stdout: read + read},
		{name: "in Ask without a workflow", program: recordsProgram("INSERT INTO plan(label) VALUES ('answer the question')"), request: wire.CreateSessionRequest{Mode: new(wire.SessionModeAsk)}, code: `"change_without_workflow":true`},
		{name: "rolled back", program: recordsProgram("BEGIN; " + editsPlan + "ROLLBACK; " + readsPlan), plan: []string{seededPlan}, stdout: "1|pending||\n"},
		{name: "with a state that no item has", program: recordsProgram("UPDATE plan SET state = 'finished' WHERE id = 1"), plan: []string{seededPlan}, code: `"database_allowed_values":["pending","done","na","optional"]`},
		{name: "with a position in words", program: recordsProgram("UPDATE plan SET position = 'first' WHERE id = 1"), plan: []string{seededPlan}, code: `"reason":"whole_number_required"`},
		{
			name: "with an unknown result", plan: []string{seededPlan}, code: policycode.CommandPlanInvalid.String(),
			program: recordsProgram("BEGIN; " + editsPlan + "INSERT INTO result_acknowledgements(result_ref) VALUES ('no-such-result'); COMMIT"),
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := p.withClient(t, programModel(map[string]any{"command": c.program}), c.request, "")
			s.coordinates(t)
			if c.plan != nil {
				s.h.SeedProgress(t, t.Context(), s.session)
			}
			testutil.FailErr(t, "prompt", s.prompt(t.Context()))
			if got := s.plan(t); !slices.Equal(got, c.plan) {
				t.Errorf("plan %v, want %v: %s", got, c.plan, s.toolText(t))
			}
			if c.code != "" {
				if got := s.toolText(t); !strings.Contains(got, c.code) {
					t.Errorf("result does not carry %s: %s", c.code, got)
				}
				return
			}
			if got := s.outcome(t, "program-1"); got.Status != 0 || got.Stdout != c.stdout {
				t.Errorf("read %q, want %q (%+v)", got.Stdout, c.stdout, got)
			}
			if s.h.Store.Evidence.SessionUntrustedContent(s.session) {
				t.Error("a chat that read its own plan counts as one that read untrusted content")
			}
		})
	}
}

// A Python program names an item by the number its insert returned. What it
// rolled back leaves nothing but a used number; what it committed is the plan.
func TestAPythonProgramEditsThePlanInOneCommit(t *testing.T) {
	run, _ := newSecretSinkRun(t)
	requirePythonHTTPRuntime(t, run)
	s := &commandProgramSession{h: run.h, session: run.session}
	s.coordinates(t)
	before := s.plan(t)
	results := runRecordSteps(t, run, recordScript(`import os, sqlite3
con = sqlite3.connect(os.environ["db"] + "/records.db")

def add(label):
    item = con.execute("INSERT INTO plan(label) VALUES (?) RETURNING id", (label,)).fetchone()[0]
    con.execute("INSERT INTO plan_checks(plan_id, kind, artifact_kind, artifact_identity, artifact_version, selector, expected) VALUES (?, 'suite', 'source_tree', 'tree', '1', './...', 'pass')", (item,))
    return item

con.execute("BEGIN")
add("withdrawn")
con.rollback()
con.execute("BEGIN")
kept = add("check the notes")
con.execute("UPDATE plan SET state = 'done' WHERE id = 1")
con.execute("COMMIT")
for row in con.execute("SELECT p.id = ?, c.decision FROM plan p JOIN plan_checks c ON c.plan_id = p.id", (kept,)):
    print("read back", *row)
`))
	if got := results[0].Content; !strings.Contains(got, "read back 1 unverified") {
		t.Errorf("the program printed %s", got)
	}
	want := []string{"p1 done " + strings.TrimPrefix(before[0], "p1 pending "), "p3 pending check the notes"}
	if got := s.plan(t); !slices.Equal(got, want) {
		t.Errorf("plan %v, want %v", got, want)
	}
}

// Each change that an agent makes to its plan takes one statement, or one
// commit when it both removes and adds, and its answer counts what changed. A
// statement that matches no item leaves the plan, and its answer says so. Every
// answer names the items that are still to be done by the ID to change them with.
func TestEachChangeOfThePlanIsOneCommitWithItsCount(t *testing.T) {
	p := newProgramHost(t)
	const three = "INSERT INTO plan(label) VALUES ('read the notes'), ('write the summary'), ('check the links'); "
	wrote := func(changed, same int) guidance.RowWrites {
		return guidance.RowWrites{Relation: recordrelations.Plan, Write: "w", Changed: changed, Same: same}
	}
	matchedNothing := func(form recordrelations.WriteFormKind) guidance.RowWrites {
		return guidance.RowWrites{Relation: recordrelations.Plan, Write: "u", Unmatched: form}
	}
	rest := []string{"p2 pending read the notes", "p3 pending write the summary", "p4 pending check the links"}
	for _, c := range []struct {
		name, sql string
		plan      []string
		told      []guidance.RowWrites
	}{
		{"tick one", "UPDATE plan SET state = 'done' WHERE id = 1", append([]string{"p1 done wiring test plan"}, rest...), []guidance.RowWrites{wrote(4, 0)}},
		{"tick several", "UPDATE plan SET state = 'done' WHERE id IN (1, 2, 3)", []string{"p1 done wiring test plan", "p2 done read the notes", "p3 done write the summary", rest[2]}, []guidance.RowWrites{wrote(6, 0)}},
		{"tick and rename", "UPDATE plan SET state = 'done', label = 'read both notes' WHERE id = 2", append([]string{seededPlan, "p2 done read both notes"}, rest[1:]...), []guidance.RowWrites{wrote(4, 0)}},
		{"replace the plan", "BEGIN; DELETE FROM plan; INSERT INTO plan(label, state) VALUES ('start over', 'done'), ('finish', 'pending'); COMMIT", []string{"p5 done start over", "p6 pending finish"}, []guidance.RowWrites{wrote(9, 0)}},
		{"say it again", "UPDATE plan SET state = 'pending' WHERE id = 1", append([]string{seededPlan}, rest...), []guidance.RowWrites{wrote(3, 1)}},
		{"tick an item by another name", "UPDATE plan SET state = 'done' WHERE id = 'p1'", append([]string{seededPlan}, rest...), []guidance.RowWrites{wrote(3, 0), matchedNothing(recordrelations.WriteFormUpdate)}},
		{"tick an item that is not there", "UPDATE plan SET state = 'done' WHERE id = 99", append([]string{seededPlan}, rest...), []guidance.RowWrites{wrote(3, 0), matchedNothing(recordrelations.WriteFormUpdate)}},
		{"change an item and remove it", "BEGIN; UPDATE plan SET state = 'na', label = 'given up' WHERE id = 2; DELETE FROM plan WHERE id = 2; COMMIT", append([]string{seededPlan}, rest[1:]...), []guidance.RowWrites{wrote(4, 0)}},
		{"change an item that was removed", "BEGIN; DELETE FROM plan WHERE id = 1; UPDATE plan SET state = 'na' WHERE id = 1; COMMIT", rest, []guidance.RowWrites{wrote(4, 0), matchedNothing(recordrelations.WriteFormUpdate)}},
		{"remove an item that is not there", "DELETE FROM plan WHERE label = 'no such item'", append([]string{seededPlan}, rest...), []guidance.RowWrites{wrote(3, 0), matchedNothing(recordrelations.WriteFormDelete)}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := p.withClient(t, programModel(map[string]any{"command": recordsProgram(three + c.sql)}), wire.CreateSessionRequest{}, "")
			s.coordinates(t)
			s.h.SeedProgress(t, t.Context(), s.session)
			testutil.FailErr(t, "prompt", s.prompt(t.Context()))
			if got := s.plan(t); !slices.Equal(got, c.plan) {
				t.Errorf("plan %v, want %v", got, c.plan)
			}
			answer := s.toolText(t)
			for _, line := range guidance.RenderRowWrites(c.told) {
				if !strings.Contains(answer, line) {
					t.Errorf("the answer lacks %q: %s", line, answer)
				}
			}
			for _, item := range c.plan {
				if id, label, open := strings.Cut(strings.TrimPrefix(item, "p"), " pending "); open && !strings.Contains(answer, id+" \""+label+"\"") {
					t.Errorf("the answer does not name item %s %q: %s", id, label, answer)
				}
			}
		})
	}
}

// A statement that matches no item is answered with the items there are, also
// when nothing else in the call names them.
func TestAnUnmatchedChangeNamesTheItemsThereAre(t *testing.T) {
	p := newProgramHost(t)
	for name, sql := range map[string]string{
		"alone": "UPDATE plan SET state = 'done' WHERE id = 'p1'", "in a transaction": "BEGIN; UPDATE plan SET state = 'done' WHERE id = 'p1'; COMMIT",
	} {
		t.Run(name, func(t *testing.T) {
			s := p.withClient(t, programModel(map[string]any{"command": recordsProgram(sql)}), wire.CreateSessionRequest{}, "")
			s.coordinates(t)
			s.h.SeedProgress(t, t.Context(), s.session)
			testutil.FailErr(t, "prompt", s.prompt(t.Context()))
			if answer := s.toolText(t); !strings.Contains(answer, `1 pending "wiring test plan"`) {
				t.Errorf("the answer names no item: %s", answer)
			}
		})
	}
}
