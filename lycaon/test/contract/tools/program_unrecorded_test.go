package contract

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/toolfixture"
)

func TestCommandWithAnUnrecordedResult(t *testing.T) {
	pipeline := toolcontract.ProgramConstructOperation(toolcontract.ConstructPipeline)
	subshell := toolcontract.ProgramConstructOperation("( )")
	for _, tc := range []struct {
		name, body, operation string
		redirect              string
		written               bool
	}{
		{"simple", "cat input > out", "read", "", false},
		{"group_first", "{ cat input; head input; } > out", "read", "", false},
		{"group_last", "{ echo first; cat input; } > out", "read", "", false},
		{"subshell_inner", "(cat input) > out", "read", "", false},
		{"subshell", "(cat input) > out", subshell, "", false},
		{"loop", "for x in a b; do cat input; done > out", "read", "", false},
		{"first_stage", "cat input | head > out", "read", "", false},
		{"last_stage", "echo replacement | cat > out", "read", "", false},
		{"pipeline", "cat input | head > out", pipeline, "", false},
		{"batch_child", "echo input | xargs cat > out", "read", "", false},
		{"batch", "echo input | xargs cat > out", "xargs", "", false},
		{"batch_pipeline", "echo input | xargs cat > out", pipeline, "", false},
		{"two_destinations", "cat input > out 2> other", "write", "written", true},
		{"written", "cat input > out", "write", "written", true},
		{"withheld", "false > out", "write", "withheld", false},
		{"inner_write", "(cat input > out; cat out)", subshell, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := toolfixture.NewProgramFixture(t)
			db, root := f.Seed.Database, f.Seed.Dir
			ctx := t.Context()
			in, dest, later := filepath.Join(root, "input"), filepath.Join(root, "out"), filepath.Join(root, "later")
			contractcheck.FailErr(t, "prepare source", os.WriteFile(in, []byte("replacement\n"), 0o600))
			contractcheck.FailErr(t, "prepare destination", os.WriteFile(dest, []byte("original\n"), 0o600))
			other := filepath.Join(root, "other")
			if tc.name == "two_destinations" {
				contractcheck.FailErr(t, "prepare second destination", os.WriteFile(other, []byte("untouched"), 0o600))
			}
			_, err := db.ExecContext(ctx, `CREATE TRIGGER fail_child_receipt BEFORE UPDATE OF state ON invocation_program_executions
				WHEN NEW.state IN ('completed','failed') AND NEW.operation_id='`+tc.operation+`'
				AND ('`+tc.redirect+`'<>'written' OR NEW.published_revision<>'')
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
			if reject == nil || reject.Code != policycode.ToolOwnerFailed || reject.BeforeEffect {
				t.Errorf("recording failure lost: %+v", reject)
			} else if tc.redirect != "" {
				if reject.Data["command_redirect_outcome"] != tc.redirect {
					t.Errorf("wrong destination outcome: %+v", reject.Data)
				}
			} else if reject.Data["command_exit_recorded"] != true || reject.Data["command_exit_status"] != 0 {
				t.Errorf("missing command status on recording failure: %+v", reject.Data)
			}
			want := "original\n"
			if tc.written {
				want = "replacement\n"
			}
			check := func() {
				t.Helper()
				if tc.name == "two_destinations" {
					data, err := os.ReadFile(other)
					contractcheck.FailErr(t, "read second destination", err)
					var writes, withheld int
					err = db.QueryRowContext(ctx, `SELECT count(*),
						count(*) FILTER (WHERE NOT owner_started AND state='failed' AND evidence_kind=? AND effect_certainty='none')
						FROM invocation_program_executions WHERE operation_id='write'`, toolcontract.OutputWithheld).Scan(&writes, &withheld)
					contractcheck.FailErr(t, "read destination receipts", err)
					if string(data) != "untouched" || writes != 2 || withheld != 1 {
						t.Errorf("second destination=%q writes=%d withheld=%d", data, writes, withheld)
					}
				}
				content, err := os.ReadFile(dest)
				contractcheck.FailErr(t, "read destination", err)
				_, statErr := os.Stat(later)
				if string(content) != want || !errors.Is(statErr, os.ErrNotExist) || runErr == nil {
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

func TestRefusedCommandWithAnUnrecordedResult(t *testing.T) {
	f := toolfixture.NewProgramFixture(t)
	db, root := f.Seed.Database, f.Seed.Dir
	_, err := db.ExecContext(t.Context(), `CREATE TRIGGER fail_refusal BEFORE UPDATE OF state ON invocation_program_executions
		WHEN NEW.state='refused'
		BEGIN SELECT RAISE(ABORT, 'cannot settle refusal'); END`)
	contractcheck.FailErr(t, "interrupt refusal settlement", err)
	tc := gitProgramContext(root)
	tc.Identity.Agent = "implement"
	_, err = f.Invoke(t, `cat "$db/`+workspace.RecordsName+`" || echo unexpected > later`, tc)
	var missing *commandprogram.ResultNotRecorded
	reject := toolrejection.AsToolReject(err)
	feedback, ok := guidance.RefusalFromError(err)
	if !errors.As(err, &missing) || reject == nil || reject.Code != policycode.CommandDatabaseOperandProtected ||
		reject.Data["command_refusal_unrecorded"] != true || !ok || feedback.Code() != reject.Code || feedback.Body == "" {
		t.Fatalf("refused command lost its reason or receipt failure: reject=%+v missing=%+v err=%v", reject, missing, err)
	}
	if _, err := os.Stat(filepath.Join(root, "later")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("later destination: %v", err)
	}
}
