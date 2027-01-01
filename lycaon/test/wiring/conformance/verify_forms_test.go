package conformance_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/commandconformance"
	"github.com/lycaon/lycaon/test/wiring"
)

const (
	verifiedFile = "sub/a.txt"
	// The case's program names the executions of its own turn by these words.
	inspectedExecution, checkedExecution = "INSPECTED", "CHECKED"
)

var verifyFormContracts = []contractCase{
	{
		Case: commandconformance.Case{
			ID: "verify-piped-check", Commands: []string{"verify"},
			Program: `printf 'alpha\n' | verify`,
		},
		Stdout: "alpha\n",
	},
	{
		Case: commandconformance.Case{
			ID: "verify-execution-forms", Commands: []string{"verify"},
			Forms:   []string{"verify:--execution", "verify:--inspection-note"},
			Program: `verify p2 --execution ` + inspectedExecution + ` --inspection-note 'both lines are there'; verify p2 --execution ` + checkedExecution,
		},
		Turn:     verifyExecutionTurn,
		Validate: verifyExecutionRecords,
	},
}

// verifyExecutionTurn declares that reading the file exits with zero, reads it
// twice after that, and has the program judge those two readings.
func verifyExecutionTurn(t *testing.T, r *conformanceRunner, sessionID string, c commandconformance.Case) []wiring.CitableStep {
	t.Helper()
	const read = "cat " + verifiedFile
	type reading struct{ id, selector string }
	readings := func() []reading {
		var out []reading
		rows, err := r.h.DB.QueryContext(t.Context(), `
			SELECT e.id, e.operation_id || '@' || e.arguments_digest
			FROM invocation_program_executions e
			JOIN invocation_programs p ON p.id = e.program_id
			JOIN invocation_receipts r ON r.id = p.parent_receipt_id
			WHERE r.session_id = ? AND e.native_command = 'cat'
			ORDER BY e.started_at, e.ordinal`, sessionID)
		if err != nil {
			t.Errorf("read the turn's executions: %v", err)
			return nil
		}
		defer rows.Close()
		for rows.Next() {
			var next reading
			if err := rows.Scan(&next.id, &next.selector); err != nil {
				t.Errorf("scan an execution: %v", err)
			}
			out = append(out, next)
		}
		if err := rows.Err(); err != nil {
			t.Errorf("list the turn's executions: %v", err)
		}
		return out
	}
	digest := sha256.Sum256(c.Workspace(r.seed)[verifiedFile].Data)
	return []wiring.CitableStep{
		{Command: read},
		{Call: func() wire.ToolCall {
			selector := ""
			if done := readings(); len(done) == 1 {
				selector = done[0].selector
			} else {
				t.Errorf("executions before the declaration = %+v", done)
			}
			return wire.ToolCall{ID: "declare-" + c.ID, Name: "command", Args: wiring.RowsCommand("BEGIN; INSERT INTO plan(label) VALUES ('Read the file'); " +
				"INSERT INTO plan_checks(plan_id, kind, artifact_kind, artifact_identity, artifact_version, selector, expected) SELECT id, 'exit_status', 'file', '" +
				verifiedFile + "', '" + hex.EncodeToString(digest[:]) + "', '" + strings.ReplaceAll(selector, "'", "''") + "', '0' FROM plan WHERE label = 'Read the file'; COMMIT")}
		}},
		{Command: read + "; " + read},
		{Call: func() wire.ToolCall {
			program := c.Program
			if done := readings(); len(done) == 3 {
				program = strings.NewReplacer(inspectedExecution, done[1].id, checkedExecution, done[2].id).Replace(program)
			} else {
				t.Errorf("executions before the check = %+v", done)
			}
			return wire.ToolCall{ID: "call-" + c.ID, Name: "command", Args: map[string]any{"command": program}}
		}},
	}
}

// A note says what was seen and proves nothing; the execution itself does.
func verifyExecutionRecords(t *testing.T, obs runtimeObservation) {
	t.Helper()
	var records []progress.VerificationRecord
	for line := range strings.Lines(obs.Outcome.Stdout) {
		var record progress.VerificationRecord
		testutil.FailErr(t, "decode verification record", json.Unmarshal([]byte(line), &record))
		records = append(records, record)
	}
	if len(records) != 2 {
		t.Fatalf("records = %q", obs.Outcome.Stdout)
	}
	inspected, checked := records[0], records[1]
	if inspected.Decision.Status != wire.VerificationDecisionUnverified || len(inspected.History) != 1 || inspected.History[0].Observation.InspectionNote != "both lines are there" {
		t.Errorf("inspected = %+v", inspected)
	}
	if checked.Decision.Status != wire.VerificationDecisionVerified || len(checked.History) != 2 {
		t.Errorf("checked = %+v", checked)
	}
}
