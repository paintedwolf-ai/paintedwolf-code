package toolhost

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestComposedCommandRefusalsFollowRecordedAdmission(t *testing.T) {
	for _, tc := range []struct {
		name, source, code string
		needsChecklist     bool
		wantAdmission      bool
		wantEffects        bool
	}{
		{name: "redirect replace", source: "cat <<'EOF' > target\ntext\nEOF", code: "PROGRESS_MISSING", needsChecklist: true},
		{name: "redirect append", source: "printf 'text' >> target", code: "PROGRESS_MISSING", needsChecklist: true},
		{name: "read outside roots", source: "cat ../outside", code: "SURVEY_PATH_ESCAPE", wantAdmission: true},
		{name: "listener query invalid port", source: "lsof -i :0", code: "COMMAND_OPERAND_INVALID"},
		{name: "listener query invalid state", source: "lsof -i :80 -sTCP:ESTABLISHED", code: "COMMAND_OPERAND_INVALID"},
		{name: "invalid sleep duration", source: "sleep bogus", code: "COMMAND_OPERAND_INVALID"},
		{name: "invalid process query pattern", source: "pgrep '['", code: "COMMAND_OPERAND_INVALID"},
		{name: "invalid process signal pattern", source: "pkill '['", code: "COMMAND_OPERAND_INVALID"},
		{name: "missing job target", source: "kill", code: "COMMAND_OPERAND_INVALID"},
		{name: "invalid job signal", source: "kill -s BOGUS 123", code: "COMMAND_OPERAND_INVALID"},
		{name: "nohup reserved redirect", source: "nohup printf x > nohup.out", code: "COMMAND_OPTION_UNSUPPORTED"},
		{name: "redirect refused after read", source: "ls; printf text > target", code: "PROGRESS_MISSING", needsChecklist: true, wantAdmission: true},
		{name: "read refused after write", source: "printf text > target; cat ../outside", code: "SURVEY_PATH_ESCAPE", wantAdmission: true, wantEffects: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newComposedProgramFixture(t)
			if tc.code == "SURVEY_PATH_ESCAPE" {
				outside := filepath.Join(filepath.Dir(f.Dir), "outside")
				testutil.FailErr(t, "write outside fixture", os.WriteFile(outside, []byte("outside-secret\n"), 0o600))
				t.Cleanup(func() { _ = os.Remove(outside) })
			}
			if tc.needsChecklist {
				testutil.FailErr(t, "clear progress", f.ClearProgress())
			}
			out := &tools.ToolInvocationOut{}
			var progress []api.CommandProgramReceipt
			f.Configure = func(call *tools.ToolContext) {
				call.Effects.Out = out
				call.Effects.ReportProgress = func(update api.ToolProgress) {
					if receipt := update.CommandProgram; receipt != nil {
						progress = append(progress, *receipt)
					}
				}
			}
			raw, err := f.Call(t, t.Context(), tc.source)
			testutil.FailErr(t, "invoke fixture program", err)
			result := decodeProgramOutcome(t, raw)
			refusal := out.ProgramRefusal
			if result.State != "rejected" || result.Refusal == nil || result.Refusal.Code != tc.code ||
				refusal == nil || refusal.Code != tc.code || refusal.BeforeAdmission == tc.wantAdmission {
				t.Fatalf("outcome=%+v, refusal=%+v, visibility facts=%+v", result, result.Refusal, refusal)
			}
			if out.ProgramProgressPublished() != tc.wantAdmission || (len(progress) != 0) != tc.wantAdmission {
				t.Fatalf("published latch=%v, frames=%d, want activity=%v", out.ProgramProgressPublished(), len(progress), tc.wantAdmission)
			}
			for _, frame := range progress {
				if len(frame.Activities) == 0 {
					t.Fatalf("published an empty progress receipt: %+v", frame)
				}
			}
			var started, refused int
			err = f.Database.QueryRowContext(t.Context(), `SELECT COUNT(*) FILTER (WHERE owner_started=1), COUNT(*) FILTER (WHERE state='refused') FROM invocation_program_executions WHERE program_id=?`, result.ProgramID).Scan(&started, &refused)
			testutil.FailErr(t, "read child receipts", err)
			wantRefused := 1
			if tc.needsChecklist {
				wantRefused = 2
			}
			if (started > 0) != tc.wantAdmission || refused != wantRefused {
				t.Fatalf("recorded %d starts and %d refusals", started, refused)
			}
			if (result.CompletedEffects > 0) != tc.wantEffects || result.UncertainEffects != 0 {
				t.Fatalf("unexpected effects: %+v", result)
			}
			if tc.code == "SURVEY_PATH_ESCAPE" && (result.Stdout != "" || strings.Contains(result.Stderr, "outside-secret")) {
				t.Fatalf("out-of-root content leaked: stdout=%q stderr=%q", result.Stdout, result.Stderr)
			}
			data, err := os.ReadFile(filepath.Join(f.Dir, "target"))
			if tc.wantEffects {
				testutil.FailErr(t, "read committed target", err)
				if string(data) != "text" {
					t.Fatalf("committed target = %q", data)
				}
			} else if !os.IsNotExist(err) {
				t.Fatalf("refused operation altered target: %q, %v", data, err)
			}
		})
	}
}

func TestScratchRedirectDoesNotRequireProjectChecklist(t *testing.T) {
	f := newComposedProgramFixture(t)
	testutil.FailErr(t, "clear progress", f.ClearProgress())
	outcome := callComposedProgram(t, f, `printf '%s' fixture > "$scratch/target"`)
	if outcome.Status != 0 || outcome.Refusal != nil {
		t.Fatalf("scratch redirect = %+v, refusal=%+v", outcome, outcome.Refusal)
	}
	data, err := os.ReadFile(filepath.Join(f.ScratchDir, "target"))
	testutil.FailErr(t, "read scratch redirect", err)
	if string(data) != "fixture" {
		t.Fatalf("scratch redirect = %q", data)
	}
}
