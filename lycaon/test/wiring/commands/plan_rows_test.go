package commands

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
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
	readsPlan = `SELECT p.id, p.state, c.decision, c.reason FROM plan p LEFT JOIN plan_checks c ON c.plan_id = p.id ORDER BY p.position`
)

func recordsProgram(sql string) string { return `sqlite3 "$db/records.db" "` + sql + `"` }

// One transaction changes the plan and its checks, the program reads them back
// before and after the commit, and the app's plan is the same one. An unbacked
// finding beside them refuses all of it. Ask mode keeps its own plan too.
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
		{name: "in Ask", program: recordsProgram("BEGIN; " + editsPlan + "COMMIT; " + readsPlan), request: wire.CreateSessionRequest{Mode: new(wire.SessionModeAsk)}, plan: edited, stdout: read},
		{name: "rolled back", program: recordsProgram("BEGIN; " + editsPlan + "ROLLBACK; " + readsPlan), plan: []string{seededPlan}, stdout: "1|pending||\n"},
		{
			name: "with an unbacked finding", plan: []string{seededPlan}, code: policycode.FindingUngrounded.String(),
			program: recordsProgram("BEGIN; " + editsPlan + "INSERT INTO shared_findings(summary, ref) VALUES ('The service answers', 'src/never-read.go'); COMMIT"),
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := p.programWithArgs(t, map[string]any{"command": c.program}, c.request, "")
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
		})
	}
}
