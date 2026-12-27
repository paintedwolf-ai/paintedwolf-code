package contract

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/toolfixture"
)

func TestCommandWithAnUnrecordedResult(t *testing.T) {
	for _, tc := range []struct{ name, body, operation string }{
		{"simple", "cat input > out", "read"},
		{"group", "{ cat input; } > out", "read"},
		{"subshell", "(cat input) > out", toolcontract.ProgramConstructOperation("( )")},
		{"loop", "for x in a b; do cat input > out; done", "read"},
		{"pipeline", "cat input | head > out", "read"},
		{"batch", "echo input | xargs cat > out", "read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := toolfixture.NewProgramFixture(t)
			db, root := f.Seed.Database, f.Seed.Dir
			ctx := t.Context()
			in, dest, later := filepath.Join(root, "input"), filepath.Join(root, "out"), filepath.Join(root, "later")
			contractcheck.FailErr(t, "prepare source", os.WriteFile(in, []byte("replacement\n"), 0o600))
			contractcheck.FailErr(t, "prepare destination", os.WriteFile(dest, []byte("original\n"), 0o600))
			_, err := db.ExecContext(ctx, `CREATE TRIGGER fail_child_receipt BEFORE UPDATE OF state ON invocation_program_executions
				WHEN NEW.state='completed' AND NEW.operation_id='`+tc.operation+`'
				BEGIN SELECT RAISE(ABORT, 'cannot settle child'); END`)
			contractcheck.FailErr(t, "interrupt settlement", err)
			call := gitProgramContext(root)
			call.Identity.Agent = "implement"
			out, runErr := f.Invoke(t, "set +e; "+tc.body+" || true; echo unexpected > later; exit 0", call)
			var id string
			err = db.QueryRowContext(ctx, `SELECT id FROM invocation_program_executions WHERE operation_id=? AND state IN ('prepared','running','waiting')`, tc.operation).Scan(&id)
			if err != nil {
				var states string
				_ = db.QueryRowContext(ctx, `SELECT group_concat(operation_id||':'||state) FROM invocation_program_executions`).Scan(&states)
				t.Fatalf("missing unsettled %s: %v, states %s, program %s, err %v", tc.operation, err, states, out.State, runErr)
			}
			reject := toolrejection.AsToolReject(runErr)
			if reject == nil || reject.Code != policycode.ToolOwnerFailed || reject.BeforeEffect || reject.Data["command_exit_recorded"] != true || reject.Data["command_exit_status"] != 0 {
				t.Errorf("missing command status on recording failure: %+v", reject)
			}
			check := func() {
				t.Helper()
				content, err := os.ReadFile(dest)
				contractcheck.FailErr(t, "read destination", err)
				_, statErr := os.Stat(later)
				if string(content) != "original\n" || !errors.Is(statErr, os.ErrNotExist) || runErr == nil {
					t.Errorf("after failing to record %s: out=%q, later=%v, program error=%v", tc.operation, content, statErr, runErr)
				}
			}
			check()
			reopened := invocation.NewSQLRecorder(db)
			_, err = reopened.InterruptRunningSession(ctx, f.Seed.Session)
			contractcheck.FailErr(t, "recover the session", err)
			var unknown bool
			err = db.QueryRowContext(ctx, `SELECT state='interrupted' AND effect_certainty='unknown' AND status_code IS NULL FROM invocation_program_executions WHERE id=?`, id).Scan(&unknown)
			contractcheck.FailErr(t, "read interrupted operation", err)
			if !unknown {
				t.Fatal("recovery claimed an outcome for an unrecorded operation")
			}
			check()
		})
	}
}
