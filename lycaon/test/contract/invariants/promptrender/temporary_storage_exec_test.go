package promptrender

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

var temporaryNames = []string{"TMPDIR", "TMP", "TEMP"}

const printTemporary = "import os\nfor k in ('TMPDIR', 'TMP', 'TEMP'):\n    print('pw-temp', os.environ.get(k, ''))\n"

// privateTemporaryProbes execute each Portable Python program in the guest.
// A probe that observes runs caller code printing the folder variables. A
// program that runs no caller code cannot show its environment; it executes
// in the same guest bootstrap, which sets the private folder for every run
// before the program starts. A new catalog program needs a probe here.
var privateTemporaryProbes = map[string]struct {
	args       []string
	file, body string
	observes   bool
}{
	"pytest":      {args: []string{"-q", "-s", "test_temporary.py"}, file: "test_temporary.py", body: "def test_temporary():\n    " + strings.ReplaceAll(strings.TrimSpace(printTemporary), "\n", "\n    ") + "\n", observes: true},
	"markdown-it": {args: []string{"input.md"}, file: "input.md", body: "# Temporary\n"},
}

// Every distinct temporary-folder claim in the host-state matrix holds when
// executed: external programs and a writable python run see the session program
// temporary folder. Each program the cell lists, and a read-only python run,
// see a private folder instead.
func TestTemporaryStorageClaimsExecute(t *testing.T) {
	ctx := t.Context()
	stock, err := LoadStock(ctx)
	contractcheck.FailErr(t, "LoadStock failed", err)
	sum, err := RunCartesianMatrix(ctx, stock)
	contractcheck.FailErr(t, "RunCartesianMatrix failed", err)
	claims := slices.SortedFunc(maps.Keys(sum.TemporaryStorageClaims), func(a, b TemporaryStorageClaim) int {
		return strings.Compare(claimKey(a), claimKey(b))
	})
	var external, python, empty, listed bool
	for _, c := range claims {
		external, python = external || c.External, python || c.PythonTool
		empty, listed = empty || c.Programs == "", listed || c.Programs != ""
	}
	if !external || !python || !empty || !listed {
		t.Fatalf("matrix claims miss a host state: external=%t python=%t empty-list=%t listed=%t", external, python, empty, listed)
	}
	// Compare observed matrix claims against this test's own probe table in
	// both directions before guest execution (so a dropped or unlisted program
	// fails even when the optional bundled Python image is not staged).
	observedPrograms := map[string]bool{}
	for _, c := range claims {
		for _, program := range c.ProgramList() {
			observedPrograms[program] = true
		}
	}
	for program := range privateTemporaryProbes {
		if !observedPrograms[program] {
			t.Fatalf("expected Portable Python program %q was never observed in matrix claims", program)
		}
	}
	for program := range observedPrograms {
		if _, ok := privateTemporaryProbes[program]; !ok {
			t.Fatalf("matrix claims listed Portable Python program %q without an independent guest probe", program)
		}
	}
	requireEmptyProgramListOmitted(t, stock)
	f := programtest.New(t, programtest.Options{})
	sessionTemp := fspath.CanonicalPath(enginepaths.ProgramTempUnder(fspath.CanonicalPath(f.ScratchDir)))
	contractcheck.FailErr(t, "create session temporary folder", os.MkdirAll(sessionTemp, 0o700))
	svc := databaseGuest(t)
	ran := map[string]bool{}
	for _, c := range claims {
		t.Logf("claim %s taught by %d cells", claimKey(c), sum.TemporaryStorageClaims[c])
		if c.External && !ran["external"] {
			ran["external"] = true
			for _, name := range temporaryNames {
				raw, err := f.Call(t, ctx, "external -- printenv "+name)
				contractcheck.FailErr(t, "external program "+name, err)
				var out command.ProgramOutcome
				contractcheck.FailErr(t, "decode external outcome", json.Unmarshal([]byte(raw), &out))
				got := strings.TrimRight(out.Stdout, "\n")
				if out.Status != 0 || fspath.CanonicalPath(got) != sessionTemp {
					t.Fatalf("external program %s=%q (status %d), want %q (%s)", name, got, out.Status, sessionTemp, raw)
				}
			}
		}
		if c.PythonTool && !ran["python"] {
			ran["python"] = true
			code := map[string]any{"code": printTemporary}
			resp := runGuest(t, svc, portablepython.ToolRequest{ReadOnly: true, RawArgs: code}, nil)
			requireTemporary(t, "read-only python tool", resp, sessionTemp, false)
			// Verify private temporary folders are isolated across consecutive runs.
			markerWrite := map[string]any{"code": `import os, pathlib
p = pathlib.Path(os.environ["TMPDIR"]) / "private-run-marker.txt"
p.write_text("from-run-1", encoding="utf-8")
print("pw-temp " + os.environ["TMPDIR"])
`}
			respRun1 := runGuest(t, svc, portablepython.ToolRequest{ReadOnly: true, RawArgs: markerWrite}, nil)
			if !respRun1.CleanCompletion || respRun1.ExitCode != 0 {
				t.Fatalf("private temp run 1 failed: exit=%d stderr=%q", respRun1.ExitCode, respRun1.Stderr)
			}
			markerCheck := map[string]any{"code": `import os, pathlib
p = pathlib.Path(os.environ["TMPDIR"]) / "private-run-marker.txt"
assert not p.exists(), f"leaked private temp marker: {p}"
print("pw-temp " + os.environ["TMPDIR"])
`}
			respRun2 := runGuest(t, svc, portablepython.ToolRequest{ReadOnly: true, RawArgs: markerCheck}, nil)
			if !respRun2.CleanCompletion || respRun2.ExitCode != 0 {
				t.Fatalf("private temp isolation run 2 failed: exit=%d stderr=%q", respRun2.ExitCode, respRun2.Stderr)
			}
			resp = runGuest(t, svc, portablepython.ToolRequest{
				RawArgs:    code,
				TempLayout: portablepython.TempLayoutConfig{AllowSharedTemp: true, SharedTempDir: filepath.ToSlash(sessionTemp)},
			}, nil)
			requireTemporary(t, "writable python tool", resp, sessionTemp, true)
		}
		for _, program := range c.ProgramList() {
			if ran[program] {
				continue
			}
			ran[program] = true
			probe, ok := privateTemporaryProbes[program]
			if !ok {
				t.Fatalf("no guest execution probe for Portable Python program %s", program)
			}
			resp := runGuest(t, svc, portablepython.ToolRequest{ReadOnly: true, Mode: pythonruntime.ModeCLI, CLI: program, Args: probe.args}, map[string]string{probe.file: probe.body})
			if !probe.observes {
				if !resp.CleanCompletion || resp.ExitCode != 0 {
					t.Fatalf("%s did not run in the guest: exit=%d stderr=%q", program, resp.ExitCode, resp.Stderr)
				}
				if program == "markdown-it" && !strings.Contains(resp.Stdout, "<h1>Temporary</h1>") {
					t.Fatalf("markdown-it stdout = %q, want rendered heading <h1>Temporary</h1>", resp.Stdout)
				}
				t.Logf("%s runs no caller code; executed in the guest bootstrap that sets the private folder", program)
				continue
			}
			requireTemporary(t, program, resp, sessionTemp, false)
		}
	}
	// Every program in this test's probe table must have been executed in the guest.
	for program := range privateTemporaryProbes {
		if !ran[program] {
			t.Fatalf("expected Portable Python program %q was never observed in matrix claims or executed", program)
		}
	}
}

// requireEmptyProgramListOmitted checks structurally that rendering
// temporary-storage.md with an empty private_tmp_programs list omits the list
// sentence rather than rendering its framing with no program names.
func requireEmptyProgramListOmitted(t *testing.T, stock *Stock) {
	t.Helper()
	ctx := t.Context()
	engine := stock.Engine()
	base := map[string]any{
		"session_scratch_dir":           "/scratch",
		"profile_command_mutation":      true,
		"profile_command_external_exec": true,
		"profile_has_python":            true,
	}
	emptyVars := maps.Clone(base)
	emptyVars["private_tmp_programs"] = []string(nil)
	emptyText, err := engine.Render(ctx, "partials/temporary-storage.md", emptyVars)
	contractcheck.FailErr(t, "render empty private_tmp_programs", err)

	actualNames := make([]string, 0, len(privateTemporaryProbes))
	for name := range privateTemporaryProbes {
		actualNames = append(actualNames, name)
	}
	slices.Sort(actualNames)
	oneVars := maps.Clone(base)
	oneVars["private_tmp_programs"] = actualNames
	oneText, err := engine.Render(ctx, "partials/temporary-storage.md", oneVars)
	contractcheck.FailErr(t, "render populated private_tmp_programs", err)

	if emptyText == oneText {
		t.Fatalf("private_tmp_programs had no effect on temporary-storage.md render: %q", emptyText)
	}
	stripped := oneText
	for _, name := range actualNames {
		if !strings.Contains(oneText, name) {
			t.Fatalf("populated temporary-storage.md omitted program %q: %q", name, oneText)
		}
		stripped = strings.ReplaceAll(stripped, "`"+name+"`", "")
		stripped = strings.ReplaceAll(stripped, name, "")
	}
	if stripped == emptyText {
		t.Fatalf("temporary-storage.md rendered the private-temporary-folder sentence with an empty list: %q", emptyText)
	}
}

func claimKey(c TemporaryStorageClaim) string {
	return strings.Join([]string{boolKey(c.External), boolKey(c.PythonTool), strings.ReplaceAll(c.Programs, "\x00", ",")}, "/")
}

func boolKey(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

func runGuest(t *testing.T, svc *portablepython.Service, req portablepython.ToolRequest, files map[string]string) *portablepython.ToolResponse {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		contractcheck.FailErr(t, "write guest file", os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600))
	}
	req.CallID, req.Actor, req.View, req.Surface = "temporary-storage", "coordinator", "primary", "agent"
	req.Roots = []pythondocuments.HostRootConfig{{ID: "visible", Dir: dir}}
	resp, err := svc.ExecuteTool(t.Context(), req)
	contractcheck.FailErr(t, "execute guest", err)
	return resp
}

// requireTemporary checks that a guest run used the session program temporary
// folder when shared, and one folder of its own otherwise.
func requireTemporary(t *testing.T, label string, resp *portablepython.ToolResponse, sessionTemp string, shared bool) {
	t.Helper()
	if !resp.CleanCompletion || resp.ExitCode != 0 {
		t.Fatalf("%s: exit=%d clean=%t stdout=%q stderr=%q", label, resp.ExitCode, resp.CleanCompletion, resp.Stdout, resp.Stderr)
	}
	values := temporaryValues(resp.Stdout)
	for i, got := range values {
		if got == "" || got != values[0] || (got == sessionTemp) != shared {
			t.Fatalf("%s: %s=%q with session folder %q, want shared = %t (stdout %q)", label, temporaryNames[i], got, sessionTemp, shared, resp.Stdout)
		}
	}
}

// temporaryValues returns TMPDIR, TMP and TEMP from a guest probe's marked
// lines, ignoring runner output around them.
func temporaryValues(stdout string) []string {
	var marked []string
	for _, line := range strings.Split(strings.TrimRight(stdout, "\n"), "\n") {
		if value, ok := strings.CutPrefix(line, "pw-temp "); ok {
			marked = append(marked, value)
		}
	}
	return append(marked, make([]string, max(0, len(temporaryNames)-len(marked)))...)[:len(temporaryNames)]
}
