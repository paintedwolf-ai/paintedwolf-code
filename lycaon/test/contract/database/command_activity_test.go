package database

import (
	"context"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/actioncard"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

const partialQuery = ".mode column\n.headers off\nWITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM c WHERE i<12000) SELECT i FROM c"

type activityReader func(context.Context, string, string) (api.CommandProgramReceipt, error)

func (n *namespaceFixture) activityReaders() map[string]activityReader {
	return map[string]activityReader{
		"live":   n.f.Recorder.LiveActivitySummary,
		"reload": invocation.NewSQLRecorder(n.f.Database).ActivitySummary,
	}
}

func (n *namespaceFixture) checkActivity(t *testing.T, out command.ProgramOutcome, want api.CommandActivityState, saves int) {
	t.Helper()
	for route, read := range n.activityReaders() {
		program, err := read(n.ctx, n.f.Session, out.ProgramID)
		testutil.FailErr(t, route, err)
		if len(program.Activities) != 1 {
			t.Fatalf("%s: SQL invocation split: %+v", route, program)
		}
		if out.Refusal != nil {
			state := api.CommandProgramStateFailed
			if want == api.CommandActivityStateRefused {
				state = api.CommandProgramStateRejected
			}
			if program.State != state || program.StopCode != out.Refusal.Code {
				t.Errorf("%s: stop lost: %+v", route, program)
			}
		}
		a := program.Activities[0]
		card := actioncard.ForActivity(program, a, api.ToolResult{Tool: toolcontract.ToolCommand}, nil)
		status := "done"
		if want != api.CommandActivityStateCompleted {
			status = "error"
		}
		if a.Phase != api.CommandActivityPhaseExecute || a.State != want || a.CompletedEffects != saves ||
			a.UncertainEffects != 0 || card.Status != status || card.Label != a.Label || card.Preview == nil {
			t.Errorf("%s: want %s with %d saves: %+v, card %+v", route, want, saves, a, card)
		}
	}
}

func TestDatabaseActivityTracksSavedWork(t *testing.T) {
	n := newNamespaceFixture(t)
	for _, tc := range []struct {
		sql    string
		status int
		saves  int
	}{
		{"SELECT 1", 0, 0},
		{"CREATE TABLE entries AS SELECT 1 AS i", 0, 1},
		{"UPDATE entries SET i=2", 0, 1},
		{"SELECT i FROM entries", 0, 0},
		{partialQuery, 3, 0},
	} {
		out := callComposedProgram(t, n.f, "sqlite3 \"$db/django.db\" \""+tc.sql+"\"")
		if out.Status != tc.status || out.CompletedEffects != tc.saves || out.Refusal != nil {
			t.Fatalf("%s: %+v", tc.sql, out)
		}
		want := api.CommandActivityStateCompleted
		if tc.status == 3 {
			want = api.CommandActivityStateFailed
		}
		n.checkActivity(t, out, want, tc.saves)
	}
}

func TestHandledExitKeepsIncompleteActivity(t *testing.T) {
	const query = "sqlite3 \"$db/django.db\" \"" + partialQuery + "\""
	for _, tc := range []struct {
		name, source string
		status       int
		want         api.CommandActivityState
	}{
		{"negated partial read", "! " + query, 3, api.CommandActivityStateFailed},
		{"handled partial read", query + " || true", 3, api.CommandActivityStateFailed},
		{"invalid predicate", "test -f source.go -a 1+1 -eq 2 || true", 2, api.CommandActivityStateFailed},
		{"no match", "grep absent source.go || true", 1, api.CommandActivityStateCompleted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newNamespaceFixture(t)
			out := callComposedProgram(t, n.f, tc.source)
			if out.Status != 0 || out.Refusal != nil || len(out.NonzeroExecutions) != 1 {
				t.Fatalf("expected one handled exit: %+v", out)
			}
			child := out.NonzeroExecutions[0]
			if child.StatusCode == nil || *child.StatusCode != tc.status {
				t.Fatalf("want status %d: %+v", tc.status, child)
			}
			for route, read := range n.activityReaders() {
				program, err := read(n.ctx, n.f.Session, out.ProgramID)
				testutil.FailErr(t, route, err)
				if program.State != api.CommandProgramStateCompleted || program.StatusCode == nil || *program.StatusCode != 0 {
					t.Fatalf("%s: enclosing command did not finish: %+v", route, program)
				}
				checkExitCard(t, route, program, child.ExecutionID, tc.want)
			}
		})
	}
}

func checkExitCard(t *testing.T, route string, program api.CommandProgramReceipt, id string, want api.CommandActivityState) {
	t.Helper()
	for _, a := range program.Activities {
		at := slices.IndexFunc(a.Steps, func(s api.CommandActivityStep) bool { return s.ID == id })
		if at < 0 {
			continue
		}
		card := actioncard.ForActivity(program, a, api.ToolResult{Tool: toolcontract.ToolCommand}, nil)
		status := "error"
		if want == api.CommandActivityStateCompleted {
			status = "done"
		}
		if a.Steps[at].State != want || a.State != want || card.Status != status {
			t.Errorf("%s: want %s, got step %s, activity %s, card %s", route, want, a.Steps[at].State, a.State, card.Status)
		}
		return
	}
	t.Errorf("%s: no activity for %s in %+v", route, id, program.Activities)
}
