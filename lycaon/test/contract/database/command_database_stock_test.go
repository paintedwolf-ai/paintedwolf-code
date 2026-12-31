package database

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell/testdata"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Check both program output and the persisted terminal stage. A working
// external executable or a masked pipe error cannot satisfy this oracle.
func registryStockCLI(t *testing.T, f *databaseFixture) {
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
	t.Run("stock", func(t *testing.T) {
		stock.Compare(t, func(t *testing.T, entry stock.Trial) {
			script := "sqlite3 "
			for _, arg := range entry.Flags {
				script += quote(arg) + " "
			}
			script += "\"$db/root.db\""
			if entry.Stdin {
				script = "printf '%s' " + quote(entry.SQL) + " | " + script
			} else {
				script += " " + quote(entry.SQL)
			}
			result := callComposedProgram(t, f, script)
			if result.Status != entry.Status || result.Stdout != entry.Out || (result.Stderr != "") != entry.Diagnostic || result.Truncated || result.CompletedEffects != 0 {
				t.Fatalf("wanted status=%d diagnostic=%t stdout=%q, got %+v", entry.Status, entry.Diagnostic, entry.Out, result)
			}
			checkSQLiteStage(t, f, result.ProgramID, entry.Status)
		})
	})
}

func checkSQLiteStage(t *testing.T, f *databaseFixture, program string, status int) {
	t.Helper()
	var count, managed int
	testutil.FailErr(t, "read SQL execution", f.Database.QueryRowContext(t.Context(), `
    SELECT count(*),coalesce(sum(operation_id='sqlite3' AND owner_invoked=1 AND status_code=?),0)
    FROM invocation_program_executions WHERE program_id=? AND (operation_id='sqlite3' OR native_command='external')`, status, program).Scan(&count, &managed))
	if count != 1 || managed != 1 {
		t.Fatalf("program %s: expected one managed sqlite3 stage exiting %d, got total=%d matched=%d", program, status, count, managed)
	}
}

func registrySQLStreams(t *testing.T, f *databaseFixture) {
	for _, tc := range []struct {
		name, script, output string
		stage                int
	}{
		{"pipeline", `printf '%s' 'select 13 as n;' | sqlite3 -json "$db/root.db" | jq -r '.[].n'; printf '%s\n' "${PIPESTATUS[*]}"`, "13\n0 0 0\n", 0},
		// Bash projects SIGPIPE as 141. The receipt retains the owner failure.
		{"closed", `sqlite3 "$db/root.db" 'WITH RECURSIVE t(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM t) SELECT x FROM t' | head -n1; printf '%s\n' "${PIPESTATUS[*]}"`, "1\n141 0\n", 1},
		{"masked-limit", `sqlite3 "$db/root.db" 'WITH RECURSIVE t(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM t WHERE x < 10001) SELECT x FROM t' | wc -l; printf '%s\n' "${PIPESTATUS[*]}"`, "10000\n3 0\n", 3},
		{"redirect", `sqlite3 -csv -header "$db/root.db" 'SELECT 42 AS n' > "$scratch/my file.csv"; cat "$scratch/my file.csv"`, "n\r\n42\r\n", 0},
		{"background", `sqlite3 "$db/root.db" 'select 57' > "$scratch/bg.txt" & wait; cat "$scratch/bg.txt"`, "57\n", 0},
	} {
		t.Run("streams/"+tc.name, func(t *testing.T) {
			result := callComposedProgram(t, f, tc.script)
			if result.Status != 0 || result.Stdout != tc.output || (result.Stderr != "") != (tc.stage == 3) || result.Truncated {
				t.Fatalf("wanted %q, got %+v", tc.output, result)
			}
			checkSQLiteStage(t, f, result.ProgramID, tc.stage)
			if tc.stage == 3 {
				var incomplete, drained int
				testutil.FailErr(t, "read delivery receipts", f.Database.QueryRowContext(t.Context(), `
					SELECT sum(operation_id='sqlite3' AND owner_invoked=1 AND status_code=3 AND complete=0 AND publication_eligible=0),
					       sum(native_command='wc' AND owner_invoked=1 AND status_code=0 AND complete=1)
					FROM invocation_program_executions WHERE program_id=?`, result.ProgramID).Scan(&incomplete, &drained))
				if incomplete != 1 || drained != 1 || result.CompletedEffects != 0 {
					t.Fatalf("incomplete=%d drained=%d effects=%d", incomplete, drained, result.CompletedEffects)
				}
			}
		})
	}
}

func TestDatabaseFailureKeepsPriorOutputAndCommit(t *testing.T) {
	for _, redirect := range []string{"", " 2>&1"} {
		t.Run("sqlite3"+redirect, func(t *testing.T) {
			n := newNamespaceFixture(t)
			const source = `sqlite3 "$db/django.db" 'CREATE TABLE saved AS SELECT 42 AS n; SELECT n FROM saved; SELECT abs(-9223372036854775808)'`
			out := n.refused(t, source+redirect)
			if out.Status != 1 || out.StopCode != policycode.CommandDatabaseStopped.String() || out.CompletedEffects != 1 || len(out.NonzeroExecutions) != 1 {
				t.Fatalf("lost the SQL failure or commit: %+v", out)
			}
			child := out.NonzeroExecutions[0]
			if child.State != api.CommandExecutionStateFailed || child.ExecutionID == "" || out.Refusal.Details["execution_id"] != child.ExecutionID || out.Refusal.Details["database_commits"] != float64(1) {
				t.Fatalf("stop does not describe the failed execution: %+v, details=%v", child, out.Refusal.Details)
			}
			const printed = "42\n"
			diagnostic := out.Stderr
			if redirect == "" {
				if out.Stdout != printed {
					t.Fatalf("output before failure = %q", out.Stdout)
				}
			} else {
				var ok bool
				diagnostic, ok = strings.CutPrefix(out.Stdout, printed)
				if !ok || out.Stderr != "" {
					t.Fatalf("redirected output = %q, stderr = %q", out.Stdout, out.Stderr)
				}
			}
			if strings.TrimSpace(diagnostic) == "" || strings.Count(diagnostic, "\n") != 1 {
				t.Fatalf("expected one diagnostic after the row, got %q", diagnostic)
			}
			read := callComposedProgram(t, n.f, `sqlite3 "$db/django.db" 'SELECT n FROM saved'`)
			if read.Status != 0 || read.Stdout != printed {
				t.Fatalf("saved rows after failure: %+v", read)
			}
		})
	}
}
