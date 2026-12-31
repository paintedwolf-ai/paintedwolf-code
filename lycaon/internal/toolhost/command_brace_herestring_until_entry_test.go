//go:build unix

package toolhost

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func TestCommandEntryBraceExpansionReachesTheFilesystemOwner(t *testing.T) {
	f := newPathsFixture(t)
	out, err := f.Call(t, t.Context(), `echo {a,b}{1,2}; echo {01..03}; echo "{a,b}"; mkdir -p "$scratch"/x/{a,b}; ls "$scratch/x"`)
	testutil.FailErr(t, "run brace program", err)
	got := decodeProgramOutcome(t, out)
	if got.Status != 0 || got.Stdout != "a1 a2 b1 b2\n01 02 03\n{a,b}\na\nb\n" || got.Refusal != nil {
		t.Fatalf("brace outcome: %+v", got)
	}
	for _, name := range []string{"a", "b"} {
		info, statErr := os.Stat(filepath.Join(f.scratch, "x", name))
		if statErr != nil || !info.IsDir() {
			t.Fatalf("mkdir did not create %s: %v", name, statErr)
		}
	}
	if executions := f.Executions(t); executions["mkdir"] != "completed;" {
		t.Fatalf("mkdir did not settle through its owner: %v", executions)
	}
}

func TestCommandEntryBraceOverTheFieldBoundRefusesBeforeDispatch(t *testing.T) {
	f := newPathsFixture(t)
	source := "mkdir ./never; echo x{1..16385}"
	_, err := f.Call(t, t.Context(), source)
	rejected := toolrejection.AsToolReject(err)
	if rejected == nil || rejected.Code != policycode.CommandLimitExceeded || rejected.Data["limit_id"] != "expanded_fields" {
		t.Fatalf("over-bound brace: %v", err)
	}
	start, _ := rejected.Data["source_start_byte"].(int)
	end, _ := rejected.Data["source_end_byte"].(int)
	if source[start:end] != "x{1..16385}" {
		t.Fatalf("refusal spans %q: %v", source[start:end], rejected.Data)
	}
	if _, statErr := os.Stat(filepath.Join(f.Dir, "never")); !os.IsNotExist(statErr) {
		t.Fatal("an earlier statement ran before brace admission")
	}
	if programs := f.Programs(t); len(programs) != 0 {
		t.Fatalf("refused program recorded %v", programs)
	}
}

func TestCommandEntryHereStringFeedsStdin(t *testing.T) {
	f := newPathsFixture(t)
	out, err := f.Call(t, t.Context(), `wc -c <<< "abc"; json='{"a":1}'; jq -c .a <<< "$json"; grep -c x <<< "$(printf 'x\nyx\nz')"`)
	testutil.FailErr(t, "run here-string program", err)
	got := decodeProgramOutcome(t, out)
	if got.Status != 0 || got.Stdout != "4\n1\n2\n" {
		t.Fatalf("here-string outcome: %+v", got)
	}
}

func TestCommandEntryUntilExitsWhenAnotherJobCreatesTheFile(t *testing.T) {
	f := newPathsFixture(t)
	// The loop polls twice with the file absent before it starts the job that
	// creates it; it then exits on the job's effect, never on elapsed time.
	program := `n=0; until [ -f done ]; do n=$((n+1)); if [ "$n" -eq 2 ]; then touch done & fi; sleep 0.1; done; wait; echo "polls $n"`
	out, err := f.Call(t, t.Context(), program)
	testutil.FailErr(t, "run readiness loop", err)
	got := decodeProgramOutcome(t, out)
	polls, parseErr := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(got.Stdout, "polls ")))
	if got.Status != 0 || got.Refusal != nil || parseErr != nil || polls < 2 {
		t.Fatalf("readiness outcome: %+v", got)
	}
	if _, statErr := os.Stat(filepath.Join(f.Dir, "done")); statErr != nil {
		t.Fatalf("the job's file is missing: %v", statErr)
	}
}

func TestCommandEntryUntilRespectsTheLoopBudget(t *testing.T) {
	f := newPathsFixture(t)
	out, err := f.Call(t, t.Context(), "until false; do :; done; echo unreachable")
	testutil.FailErr(t, "run unbounded readiness loop", err)
	got := decodeProgramOutcome(t, out)
	if got.Refusal == nil || got.Refusal.Code != "COMMAND_LIMIT_EXCEEDED" || got.Refusal.Details["limit_id"] != "loop_iterations" || strings.Contains(got.Stdout, "unreachable") {
		t.Fatalf("loop budget outcome: %+v", got)
	}
}

func TestCommandEntryAssigningDefaultAndPositionalRefusal(t *testing.T) {
	f := newPathsFixture(t)
	out, err := f.Call(t, t.Context(), `: ${PORT:=8080}; echo $PORT; echo ${PORT:=9090} ${HOST=localhost} $HOST`)
	testutil.FailErr(t, "run assigning defaults", err)
	if got := decodeProgramOutcome(t, out); got.Status != 0 || got.Stdout != "8080\n8080 localhost localhost\n" {
		t.Fatalf("assigning default outcome: %+v", got)
	}
	source := "mkdir ./never; : ${1:=x}"
	_, err = f.Call(t, t.Context(), source)
	rejected := toolrejection.AsToolReject(err)
	if rejected == nil {
		t.Fatalf("positional assignment: %v", err)
	}
	start, _ := rejected.Data["source_start_byte"].(int)
	if rejected.Code != policycode.CommandSyntaxUnsupported || start != strings.Index(source, "${1") {
		t.Fatalf("positional assignment: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(f.Dir, "never")); !os.IsNotExist(statErr) {
		t.Fatal("an earlier statement ran before parameter admission")
	}
}

// TestCatalogGoldenProgramsForBracesHereStringsUntilAndAssignments runs the
// catalog's golden programs for these forms and every excluded-* golden entry
// through the composed entry.
func TestCatalogGoldenProgramsForBracesHereStringsUntilAndAssignments(t *testing.T) {
	catalog, err := toolcontract.LanguageV1()
	testutil.FailErr(t, "catalog", err)
	var contract struct {
		Golden []struct {
			ID       string `json:"id"`
			Program  string `json:"program"`
			Expected struct {
				Stdout          string  `json:"stdout"`
				Stderr          string  `json:"stderr"`
				Status          int     `json:"status"`
				Diagnostic      *string `json:"diagnostic"`
				SemanticEffects []struct {
					Kind  string `json:"kind"`
					Path  string `json:"path"`
					Bytes string `json:"bytes"`
				} `json:"semantic_effects"`
				Receipts struct {
					ZeroProgramEffects          bool     `json:"zero_program_effects"`
					RequiredCompletedOperations []string `json:"required_completed_operations"`
				} `json:"receipts"`
				Span *struct {
					Start int `json:"start_byte"`
					End   int `json:"end_byte"`
				} `json:"source_span"`
			} `json:"expected"`
		} `json:"golden_programs"`
	}
	testutil.FailErr(t, "golden contract", json.Unmarshal(catalog.Contracts["golden"], &contract))
	seenIDs := map[string]bool{}
	ran := map[string]bool{}
	expectedIDs := map[string]bool{
		"brace-expansion":               true,
		"brace-field-bound":             true,
		"brace-zero-step":               true,
		"brace-mixed-range":             true,
		"here-string":                   true,
		"until-loop":                    true,
		"parameter-assign-default":      true,
		"parameter-assign-positional":   true,
		"excluded-trap":                 true,
		"excluded-array":                true,
		"excluded-options":              true,
		"excluded-arithmetic":           true,
		"excluded-case":                 true,
		"excluded-tilde-user":           true,
		"excluded-brace":                true,
		"excluded-here-string":          true,
		"excluded-until":                true,
		"excluded-parameter-assignment": true,
	}
	inFamily := func(id string) bool {
		return strings.HasPrefix(id, "brace-") ||
			strings.HasPrefix(id, "here-string") ||
			strings.HasPrefix(id, "until-") ||
			strings.HasPrefix(id, "parameter-assign") ||
			strings.HasPrefix(id, "excluded-")
	}
	for _, golden := range contract.Golden {
		if seenIDs[golden.ID] {
			t.Fatalf("duplicate golden program id %q", golden.ID)
		}
		seenIDs[golden.ID] = true
		if !inFamily(golden.ID) {
			continue
		}
		if !expectedIDs[golden.ID] {
			t.Errorf("unhandled golden program %q in brace/here-string/until/parameter-assign/excluded family", golden.ID)
		}
		ran[golden.ID] = true
		t.Run(golden.ID, func(t *testing.T) {
			f := newPathsFixture(t)
			out, err := f.Call(t, t.Context(), golden.Program)
			if golden.Expected.Diagnostic != nil {
				rejected := toolrejection.AsToolReject(err)
				if rejected == nil || rejected.Code.String() != *golden.Expected.Diagnostic || golden.Expected.Span == nil ||
					rejected.Data["source_start_byte"] != golden.Expected.Span.Start || rejected.Data["source_end_byte"] != golden.Expected.Span.End {
					var gotData map[string]any
					if rejected != nil {
						gotData = rejected.Data
					}
					t.Fatalf("refusal %v (data=%v out=%s), want %s at %+v", err, gotData, out, *golden.Expected.Diagnostic, golden.Expected.Span)
				}
				if len(golden.Expected.SemanticEffects) != 0 || len(golden.Expected.Receipts.RequiredCompletedOperations) != 0 {
					t.Fatalf("refused golden program %q unexpectedly declared effects %v or operations %v",
						golden.ID, golden.Expected.SemanticEffects, golden.Expected.Receipts.RequiredCompletedOperations)
				}
				if golden.Expected.Receipts.ZeroProgramEffects {
					if programs := f.Programs(t); len(programs) != 0 {
						t.Fatalf("refused golden program recorded programs %v", programs)
					}
					if executions := f.Executions(t); len(executions) != 0 {
						t.Fatalf("refused golden program recorded executions %v", executions)
					}
				}
				if _, statErr := os.Stat(filepath.Join(f.Dir, "never")); !os.IsNotExist(statErr) {
					t.Fatal("a refused golden program wrote before admission")
				}
				return
			}
			testutil.FailErr(t, "run golden program", err)
			got := decodeProgramOutcome(t, out)
			if got.Status != golden.Expected.Status || got.Stdout != golden.Expected.Stdout || got.Stderr != golden.Expected.Stderr {
				t.Fatalf("golden outcome = {status:%d stdout:%q stderr:%q}, want {status:%d stdout:%q stderr:%q}",
					got.Status, got.Stdout, got.Stderr, golden.Expected.Status, golden.Expected.Stdout, golden.Expected.Stderr)
			}
			if golden.Expected.Receipts.ZeroProgramEffects {
				if programs := f.Programs(t); len(programs) != 0 {
					t.Fatalf("zero_program_effects golden program recorded programs %v", programs)
				}
			} else if programs := f.Programs(t); len(programs) == 0 {
				t.Fatalf("golden program %q recorded no program receipt", golden.ID)
			}
			executions := f.Executions(t)
			for _, op := range golden.Expected.Receipts.RequiredCompletedOperations {
				if !strings.HasPrefix(executions[op], "completed;") {
					t.Fatalf("required completed operation %q missing from executions %v", op, executions)
				}
			}
			wroteNever := false
			for _, effect := range golden.Expected.SemanticEffects {
				if effect.Path == "" {
					t.Fatalf("semantic_effects entry %+v missing path in golden program %q", effect, golden.ID)
				}
				data, readErr := os.ReadFile(filepath.Join(f.Dir, filepath.FromSlash(effect.Path)))
				testutil.FailErr(t, "read published effect "+effect.Path, readErr)
				if string(data) != effect.Bytes {
					t.Fatalf("%s content = %q, want %q", effect.Path, string(data), effect.Bytes)
				}
				if filepath.Clean(effect.Path) == "never" {
					wroteNever = true
				}
			}
			if !wroteNever {
				if _, statErr := os.Stat(filepath.Join(f.Dir, "never")); !os.IsNotExist(statErr) {
					t.Fatalf("golden program %q wrote ./never without declaring it in semantic_effects", golden.ID)
				}
			}
		})
	}
	for id := range expectedIDs {
		if !ran[id] {
			t.Errorf("expected golden program %q was not present in catalog", id)
		}
	}
}
