package database

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/actioncard"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

func (n *namespaceFixture) checkActivity(t *testing.T, out command.ProgramOutcome, want api.CommandActivityState, saves int) {
	t.Helper()
	for route, read := range map[string]func(context.Context, string, string) (api.CommandProgramReceipt, error){
		"live":   n.f.Recorder.LiveActivitySummary,
		"reload": invocation.NewSQLRecorder(n.f.Database).ActivitySummary,
	} {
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
		card := actioncard.ForActivity(program, a, api.ToolResult{Tool: "command"}, nil)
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
		{".mode column\n.headers off\nWITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM c WHERE i<12000) SELECT i FROM c", 3, 0},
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
