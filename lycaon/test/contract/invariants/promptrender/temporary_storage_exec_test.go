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
// executed: external programs see the session program temporary folder, and
// each program the cell lists, and the python tool, see the guest's private
// folder instead.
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
	requireEmptyProgramListOmitted(t, stock)
	f := programtest.New(t, programtest.Options{})
	sessionTemp := fspath.CanonicalPath(enginepaths.ProgramTempUnder(fspath.CanonicalPath(f.ScratchDir)))
	svc := databaseGuest(t)
	ran := map[string]bool{}
	for _, c := range claims {
		t.Logf("claim %s taught by %d cells", claimKey(c), sum.TemporaryStorageClaims[c])
		if c.External && !ran["external"] {
			ran["external"] = true
			raw, err := f.Call(t, ctx, "external -- printenv "+strings.Join(temporaryNames, " "))
			contractcheck.FailErr(t, "external program", err)
			var out command.ProgramOutcome
			contractcheck.FailErr(t, "decode external outcome", json.Unmarshal([]byte(raw), &out))
			for i, got := range temporaryValues(out.Stdout) {
				if fspath.CanonicalPath(got) != sessionTemp {
					t.Fatalf("external program %s=%q, want %q (%s)", temporaryNames[i], got, sessionTemp, raw)
				}
			}
		}
		if c.PythonTool && !ran["python"] {
			ran["python"] = true
			resp := runGuest(t, svc, portablepython.ToolRequest{RawArgs: map[string]any{"code": printTemporary}}, nil)
			requirePrivate(t, "python tool", resp, sessionTemp)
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
			resp := runGuest(t, svc, portablepython.ToolRequest{Mode: pythonruntime.ModeCLI, CLI: program, Args: probe.args}, map[string]string{probe.file: probe.body})
			if !probe.observes {
				if !resp.CleanCompletion || resp.ExitCode != 0 {
					t.Fatalf("%s did not run in the guest: exit=%d stderr=%q", program, resp.ExitCode, resp.Stderr)
				}
				t.Logf("%s runs no caller code; executed in the guest bootstrap that sets the private folder", program)
				continue
			}
			requirePrivate(t, program, resp, sessionTemp)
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

	const probe = "__private_tmp_probe__"
	oneVars := maps.Clone(base)
	oneVars["private_tmp_programs"] = []string{probe}
	oneText, err := engine.Render(ctx, "partials/temporary-storage.md", oneVars)
	contractcheck.FailErr(t, "render populated private_tmp_programs", err)

	if emptyText == oneText {
		t.Fatalf("private_tmp_programs had no effect on temporary-storage.md render: %q", emptyText)
	}
	if strings.ReplaceAll(oneText, "`"+probe+"`", "") == emptyText || strings.ReplaceAll(oneText, probe, "") == emptyText {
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
	req.ReadOnly, req.CallID, req.Actor, req.View, req.Surface = true, "temporary-storage", "coordinator", "primary", "agent"
	req.Roots = []pythondocuments.HostRootConfig{{ID: "visible", Dir: dir}}
	resp, err := svc.ExecuteTool(t.Context(), req)
	contractcheck.FailErr(t, "execute guest", err)
	return resp
}

// The private folder is the runtime's declared guest scratch mount, never the
// session program temporary folder.
func requirePrivate(t *testing.T, label string, resp *portablepython.ToolResponse, sessionTemp string) {
	t.Helper()
	if !resp.CleanCompletion || resp.ExitCode != 0 {
		t.Fatalf("%s: exit=%d clean=%t stdout=%q stderr=%q", label, resp.ExitCode, resp.CleanCompletion, resp.Stdout, resp.Stderr)
	}
	for i, got := range temporaryValues(resp.Stdout) {
		if got != pythonruntime.DefaultGuestScratchMount || got == sessionTemp {
			t.Fatalf("%s: %s=%q, want the private %q (stdout %q)", label, temporaryNames[i], got, pythonruntime.DefaultGuestScratchMount, resp.Stdout)
		}
	}
}

// temporaryValues returns TMPDIR, TMP and TEMP from a guest probe's marked
// lines, or from printenv's plain lines, ignoring runner output around them.
func temporaryValues(stdout string) []string {
	var marked, plain []string
	for _, line := range strings.Split(strings.TrimRight(stdout, "\n"), "\n") {
		if value, ok := strings.CutPrefix(line, "pw-temp "); ok {
			marked = append(marked, value)
		}
		plain = append(plain, line)
	}
	values := marked
	if values == nil {
		values = plain
	}
	return append(values, make([]string, max(0, len(temporaryNames)-len(values)))...)[:len(temporaryNames)]
}
