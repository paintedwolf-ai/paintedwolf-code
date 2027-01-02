package toolhost

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestClosedCommandsRefuseUnsupportedOptionsWithoutExternalFallback(t *testing.T) {
	f := newComposedProgramFixture(t)
	testutil.FailErr(t, "write input.txt", os.WriteFile(filepath.Join(f.Dir, "input.txt"), []byte("alpha\n"), 0o644))

	// Positive control: deliberate external execution remains enabled and finds cat.
	raw, err := f.Call(t, t.Context(), "external -- cat ./input.txt")
	testutil.FailErr(t, "run deliberate external cat", err)
	if ext := decodeProgramOutcome(t, raw); ext.Refusal != nil || ext.Status != 0 || ext.Stdout != "alpha\n" {
		t.Fatalf("deliberate external cat = %+v, refusal=%+v", ext, ext.Refusal)
	}

	for _, tc := range []struct {
		name   string
		source string
		word   string
	}{
		{name: "cat unsupported option", source: "cat --not-a-version-1-option ./input.txt", word: "--not-a-version-1-option"},
		{name: "head unsupported option", source: "head --not-a-version-1-option ./input.txt", word: "--not-a-version-1-option"},
		{name: "tail unsupported follow", source: "tail -f ./input.txt", word: "-f"},
		{name: "nl unsupported option", source: "nl --not-a-version-1-option ./input.txt", word: "--not-a-version-1-option"},
		{name: "kill unsupported option", source: "kill --not-a-version-1-option 1", word: "--not-a-version-1-option"},
		{name: "pkill unsupported option", source: "pkill --not-a-version-1-option sleep", word: "--not-a-version-1-option"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := &tools.ToolInvocationOut{}
			f.Configure = func(call *tools.ToolContext) {
				call.Effects.Out = out
			}
			raw, err := f.Call(t, t.Context(), tc.source)
			testutil.FailErr(t, tc.source, err)
			result := decodeProgramOutcome(t, raw)
			if result.State != "rejected" || result.Status != 2 || result.StopCode != "COMMAND_OPTION_UNSUPPORTED" {
				t.Fatalf("outcome=%+v", result)
			}
			if result.Refusal == nil || result.Refusal.Code != "COMMAND_OPTION_UNSUPPORTED" || result.Refusal.Details["word"] != tc.word {
				t.Fatalf("refusal=%+v, want COMMAND_OPTION_UNSUPPORTED for %q", result.Refusal, tc.word)
			}
			if result.NativeGaps != 0 || result.ExecutedChildren != 0 || result.CompletedEffects != 0 || result.UncertainEffects != 0 || result.SourceWindow != nil {
				t.Fatalf("unexpected external launch or effects: %+v", result)
			}
			if out.ProgramRefusal == nil || out.ProgramRefusal.Code != "COMMAND_OPTION_UNSUPPORTED" || !out.ProgramRefusal.BeforeAdmission {
				t.Fatalf("program refusal visibility = %+v", out.ProgramRefusal)
			}
			if !strings.Contains(result.Stderr, "[COMMAND_OPTION_UNSUPPORTED]") {
				t.Fatalf("stderr %q missing COMMAND_OPTION_UNSUPPORTED", result.Stderr)
			}
			var externalOrStarted int
			err = f.Database.QueryRowContext(
				t.Context(),
				`SELECT COUNT(*) FILTER (WHERE operation_id='command' OR native_gap_json != '' OR owner_started=1) FROM invocation_program_executions WHERE program_id=?`,
				result.ProgramID,
			).Scan(&externalOrStarted)
			testutil.FailErr(t, "query child receipts", err)
			if externalOrStarted != 0 {
				t.Fatalf("recorded %d external/gap/started child rows for %q, want 0", externalOrStarted, tc.source)
			}
		})
	}

	t.Run("nested env cat unsupported option", func(t *testing.T) {
		f.Configure = nil
		raw, err := f.Call(t, t.Context(), "env cat --not-a-version-1-option ./input.txt")
		testutil.FailErr(t, "env cat", err)
		result := decodeProgramOutcome(t, raw)
		if result.State != "rejected" || result.Refusal == nil || result.Refusal.Code != "COMMAND_OPTION_UNSUPPORTED" || result.NativeGaps != 0 || result.SourceWindow != nil {
			t.Fatalf("nested env cat outcome=%+v refusal=%+v", result, result.Refusal)
		}
		var externalOrGap int
		err = f.Database.QueryRowContext(
			t.Context(),
			`SELECT COUNT(*) FILTER (WHERE operation_id='command' OR native_gap_json != '') FROM invocation_program_executions WHERE program_id=?`,
			result.ProgramID,
		).Scan(&externalOrGap)
		testutil.FailErr(t, "query nested child receipts", err)
		if externalOrGap != 0 {
			t.Fatalf("recorded %d external/gap rows for nested env cat, want 0", externalOrGap)
		}
	})
}

// An option without its value is refused with the words of the parser that read
// it, on standard error and in the refusal, for every program of the catalog.
func TestOptionErrorsCarryTheParsersWords(t *testing.T) {
	catalog, err := toolcontract.LanguageV1()
	testutil.FailErr(t, "load the command catalog", err)
	env := newPipeSemanticsEnv(t)
	checked := 0
	for _, spec := range catalog.Commands {
		for _, form := range spec.Forms {
			if form.Arity <= 0 || form.Scope != "" {
				continue
			}
			words := append(strings.Fields(spec.Name), form.Spellings[0])
			fields := make(commandprogram.Fields, len(words))
			for i, word := range words {
				fields[i].Value = word
			}
			var argvErr *commandprogram.ArgvError
			if _, err := (commandprogram.CatalogBinder{}).Bind(spec, fields); !errors.As(err, &argvErr) || argvErr.Code != policycode.CommandOperandInvalid {
				continue
			}
			checked++
			program := strings.Join(words, " ")
			out, err := env.Call(t, t.Context(), program)
			if spec.Name == commandprogram.CheckCommand {
				// The host reads a check before it starts the program.
				if reject := toolrejection.AsToolReject(err); out != "" || reject == nil || reject.Data["reason"] != argvErr.Expected {
					t.Errorf("%s = %s (%v), want a refusal saying %q", program, out, err, argvErr.Expected)
				}
				break
			}
			res := decodePipeOutcome(t, out)
			if res.Refusal == nil && res.Status != 0 && strings.Contains(res.Stderr, form.Spellings[0]) {
				// The program reports the error itself, as sqlite3 does.
				break
			}
			if res.Refusal == nil || res.Refusal.Code != argvErr.Code.String() || !strings.Contains(res.Refusal.Feedback, argvErr.Expected) || !strings.Contains(res.Stderr, argvErr.Expected) {
				t.Errorf("%s = %s (%v), want a refusal saying %q", program, out, err, argvErr.Expected)
			}
			break
		}
	}
	if checked == 0 {
		t.Fatal("no program of the catalog refused an option without its value")
	}
}
