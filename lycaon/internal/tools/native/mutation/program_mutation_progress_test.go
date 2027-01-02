package mutation_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/native/mutation"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func mutationProgramFixture(t *testing.T) *programtest.Fixture {
	t.Helper()
	return programtest.New(t, programtest.Options{Owners: func(ports programtest.OwnerPorts) func(tools.ToolContext, *projectpaths.ProgramPaths, *toolcontract.ProgramMemory, tooloutput.SpillAdmission) (command.ProgramOwners, error) {
		boundary := ports.Boundary
		mutations, err := mutation.NewOwners(native.ExecutionRevisions{Boundary: boundary}, ports.Recorder, mutation.Operations{
			Write: &native.WriteTool{Boundary: boundary}, Delete: &native.DeleteTool{Boundary: boundary},
			Move: &native.MoveTool{Boundary: boundary}, Copy: &native.CopyTool{Boundary: boundary},
			Mkdir: &native.MkdirTool{Boundary: boundary}, Chmod: &native.ChmodTool{Boundary: boundary},
			Chown: &native.ChownTool{Boundary: boundary}, Times: &native.TimesTool{Boundary: boundary},
			Extract: &native.ExtractArchiveTool{Boundary: boundary},
		})
		testutil.FailErr(t, "mutation operations", err)
		return func(tc tools.ToolContext, paths *projectpaths.ProgramPaths, memory *toolcontract.ProgramMemory, admission tooloutput.SpillAdmission) (command.ProgramOwners, error) {
			program := *mutations
			program.Revisions.Memory, program.Admission = memory, admission
			mutations := &program
			natives := map[string]command.NativeOperation{}
			for _, name := range []string{"touch", "mv", "mktemp"} {
				tool, _ := mutations.Operation(name)
				natives[name] = command.NativeOperation{Tool: tool, Prepare: func(_ context.Context, frame *projectpaths.ProgramPaths, _ commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
					prepared, err := mutations.Prepare(mutation.Program{Paths: frame}, request)
					if err != nil {
						return command.NativePrepared{}, err
					}
					return command.NativePrepared{Mode: prepared.Mode, Review: prepared.Review, Invoke: prepared.InvokeOwner}, nil
				}}
			}
			return command.ProgramOwners{Natives: natives,
				BindFileIO: func(frame *projectpaths.ProgramPaths, admit tools.CommandOutputAdmission) commandprogram.FileIO {
					publication := &mutation.Publication{Owners: mutations, Program: mutation.Program{Paths: frame}, Tools: tc, Admission: admit}
					return commandprogram.FileIO{Input: publication, Publication: publication, Sources: publication}
				},
			}, nil
		}
	}})
}

func decodeMutationOutcome(t *testing.T, raw string) command.ProgramOutcome {
	t.Helper()
	var outcome command.ProgramOutcome
	testutil.FailErr(t, "decode program outcome", json.Unmarshal([]byte(raw), &outcome))
	return outcome
}

func TestProgramProjectProgressAndScratchMove(t *testing.T) {
	f := mutationProgramFixture(t)
	testutil.FailErr(t, "clear checklist", f.ClearProgress())
	for _, source := range []string{"touch config.json", "true > config.json"} {
		raw, err := f.Call(t, t.Context(), source)
		testutil.FailErr(t, "run refused project write", err)
		outcome := decodeMutationOutcome(t, raw)
		if outcome.Refusal == nil || outcome.Refusal.Code != "PROGRESS_MISSING" || !strings.Contains(outcome.Stderr, "[PROGRESS_MISSING]") {
			page, pageErr := f.Recorder.ReadProgramPage(t.Context(), f.Session, outcome.ProgramID, "", 100)
			t.Fatalf("%q: %+v, receipts=%+v, receipt error=%v", source, outcome, page.Executions, pageErr)
		}
		if _, err := os.Stat(filepath.Join(f.Dir, "config.json")); !os.IsNotExist(err) {
			t.Fatalf("%q created project file: %v", source, err)
		}
	}
	raw, err := f.Call(t, t.Context(), `touch "$TMPDIR/temporary.txt"`)
	testutil.FailErr(t, "touch scratch", err)
	if outcome := decodeMutationOutcome(t, raw); outcome.Refusal != nil || outcome.Status != 0 {
		t.Fatalf("scratch write = %+v", outcome)
	}
	scratchFile := filepath.Join(enginepaths.ProgramTempUnder(f.ScratchDir), "temporary.txt")
	if _, err := os.Stat(scratchFile); err != nil {
		t.Fatalf("scratch file missing: %v", err)
	}
	raw, err = f.Call(t, t.Context(), `mv "$TMPDIR/temporary.txt" config.json`)
	testutil.FailErr(t, "move scratch without progress", err)
	if outcome := decodeMutationOutcome(t, raw); outcome.Refusal == nil || outcome.Refusal.Code != "PROGRESS_MISSING" {
		t.Fatalf("move admitted without checklist: %+v", outcome)
	}
	if _, err := os.Stat(scratchFile); err != nil {
		t.Fatalf("rejected move removed scratch source: %v", err)
	}
	testutil.FailErr(t, "record checklist", f.ReplaceProgress(progresstest.Item{Label: "Publish config.json"}))
	raw, err = f.Call(t, t.Context(), `mv "$TMPDIR/temporary.txt" config.json`)
	testutil.FailErr(t, "move scratch with progress", err)
	if outcome := decodeMutationOutcome(t, raw); outcome.Refusal != nil || outcome.Status != 0 {
		t.Fatalf("approved move = %+v", outcome)
	}
	if _, err := os.Stat(filepath.Join(f.Dir, "config.json")); err != nil {
		t.Fatalf("project destination missing: %v", err)
	}
	if _, err := os.Stat(scratchFile); !os.IsNotExist(err) {
		t.Fatalf("move retained scratch source: %v", err)
	}
}

// A file mktemp creates is private, and moving it into the project keeps that
// mode.
func TestProgramMktempMoveKeepsPrivateMode(t *testing.T) {
	f := mutationProgramFixture(t)
	testutil.FailErr(t, "record checklist", f.ReplaceProgress(progresstest.Item{Label: "Save saved.txt"}))
	raw, err := f.Call(t, t.Context(), `p=$(mktemp) && printf 'saved\n' > "$p" && mv "$p" saved.txt`)
	testutil.FailErr(t, "run mktemp and move", err)
	if outcome := decodeMutationOutcome(t, raw); outcome.Refusal != nil || outcome.Status != 0 {
		t.Fatalf("mktemp move = %+v", outcome)
	}
	saved := filepath.Join(f.Dir, "saved.txt")
	info, err := os.Stat(saved)
	testutil.FailErr(t, "stat moved file", err)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("moved file mode = %v, want 0600", info.Mode().Perm())
	}
	if body, err := os.ReadFile(saved); err != nil || string(body) != "saved\n" {
		t.Fatalf("moved file = %q, %v", body, err)
	}
}

func TestFailedProducerPreservesDestinationAndRetainsDiagnostic(t *testing.T) {
	f := mutationProgramFixture(t)
	path := filepath.Join(f.Dir, "report.txt")
	testutil.FailErr(t, "create existing destination", os.WriteFile(path, []byte("original"), 0o600))
	raw, err := f.Call(t, t.Context(), "external -- /bin/sh -c 'printf diagnostic; exit 7' > report.txt; printf reported")
	testutil.FailErr(t, "run failed producer with redirect", err)
	outcome := decodeMutationOutcome(t, raw)
	if outcome.Status != 0 || outcome.Stdout != "reported" || outcome.DetailRef == "" {
		t.Fatalf("program outcome = %s", raw)
	}
	data, err := os.ReadFile(path)
	testutil.FailErr(t, "read destination", err)
	if string(data) != "original" {
		t.Fatalf("destination = %q", data)
	}
	withheld, ran := false, false
	for _, child := range outcome.NonzeroExecutions {
		if child.EvidenceKind == toolcontract.OutputWithheld {
			withheld = true
			if child.OwnerInvoked || child.OutputPublishable {
				t.Fatalf("withheld write ran: %+v", child)
			}
		}
		if child.StatusCode != nil && *child.StatusCode == 7 && child.OwnerInvoked {
			ran = len(child.Outputs) > 0
		}
	}
	if !withheld || !ran {
		t.Fatalf("missing publication or producer evidence: %s", raw)
	}
	page, err := f.Recorder.ReadProgramPage(t.Context(), f.Session, outcome.ProgramID, "", 20)
	testutil.FailErr(t, "read retained child diagnostics", err)
	for _, child := range page.Executions {
		if child.StatusCode != nil && *child.StatusCode == 7 {
			if len(child.Outputs) != 1 || child.Outputs[0].Preview != "diagnostic" || !child.Outputs[0].Complete {
				t.Fatalf("retained outputs = %+v", child.Outputs)
			}
			return
		}
	}
	t.Fatal("failed producer absent from durable receipt")
}

// A command whose redirect fails to open lists that failure once, not twice
// (once at the redirect and once at the command that never ran).
func TestReceiptListsAFailedRedirectOnce(t *testing.T) {
	for _, tc := range []struct {
		name   string
		source string
		want   int
	}{
		{"output redirect into missing folder", "echo hi > missing/sub/out.txt", 1},
		{"heredoc redirect into missing folder", "cat <<'EOF' > missing/sub/app.txt\nhello\nEOF", 1},
		{"input redirect from missing file", "cat < missing/in.txt", 1},
		{"two failed redirects in one program", "echo a > missing/a.txt; echo b > missing/b.txt", 2},
		{"bad fd redirect", "echo hi >&9", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := mutationProgramFixture(t)
			raw, err := f.Call(t, t.Context(), tc.source)
			testutil.FailErr(t, "run failed redirect", err)
			outcome := decodeMutationOutcome(t, raw)
			if outcome.Status == 0 {
				t.Fatalf("status = 0, want nonzero for %q", tc.source)
			}
			if len(outcome.NonzeroExecutions) != tc.want || outcome.OmittedNonzeroExecutions != 0 {
				t.Fatalf("nonzero_executions = %d (omitted=%d), want %d: %+v",
					len(outcome.NonzeroExecutions), outcome.OmittedNonzeroExecutions, tc.want, outcome.NonzeroExecutions)
			}
		})
	}
}
