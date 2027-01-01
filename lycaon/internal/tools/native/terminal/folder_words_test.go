package terminal_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/native/terminal"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
)

// TestRefusedFolderWordsSayWhatRuns refuses a folder word in a command that
// runs as written, then runs every form the refusal offers.
func TestRefusedFolderWordsSayWhatRuns(t *testing.T) {
	for _, call := range []struct {
		name, tool string
		args       map[string]any
	}{
		{"terminal", "terminal_open", map[string]any{"observe": "screen"}},
		{"capture", "command", map[string]any{tools.CommandTerminalCapture: map[string]any{}}},
	} {
		t.Run(call.name, func(t *testing.T) {
			f := programtest.New(t, programtest.Options{Tools: []string{"command", "terminal_open", "terminal_close"}})
			root := projectroot.RootRef{ID: "r1", Label: "root", Variable: "root", Path: f.Dir, IsPrimary: true}
			gone := projectroot.RootRef{ID: "r2", Label: "gone", Variable: "gone", Path: t.TempDir()}
			var history projectroot.History
			history.Record(testdbseed.DefaultProjectID, []projectroot.RootRef{root, gone}, []projectroot.RootRef{root})
			f.Configure = func(tc *tools.ToolContext) {
				tc.Source.Roots, tc.Source.RootHistory = []projectroot.RootRef{root}, history.View(testdbseed.DefaultProjectID)
			}
			for _, dir := range []string{f.Dir, f.ScratchDir} {
				testutil.FailErr(t, "write a note", os.WriteFile(filepath.Join(dir, "note.txt"), []byte("read from "+filepath.Base(dir)+"\n"), 0o600))
			}
			registry := tools.NewDefaultRegistry()
			testutil.FailErr(t, "register the terminal", registry.Register("terminal_open", terminal.OpenHandler(f.Background)))
			testutil.FailErr(t, "register the command", registry.Register("command", (&command.CommandTool{Runner: hostcmd.NewRunner(), Boundary: f.Boundary, Background: f.Background}).Run))
			executor := toolexecution.NewExecutor(toolstest.OpenPolicy{}, registry, "fixture")
			run := func(line, cwd string) (string, error) {
				args := map[string]any{"command": line}
				if cwd != "" {
					args["cwd"] = cwd
				}
				for key, value := range call.args {
					args[key] = value
				}
				return f.Invoke(t, t.Context(), call.tool, args, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
					return executor.Invoke(ctx, call.tool, args, tc)
				})
			}
			refused := func(line string, code policycode.Code) map[string]any {
				_, err := run(line, "")
				reject := toolrejection.AsToolReject(err)
				if reject == nil || reject.Code != code || reject.Data["runs_as_written"] != true {
					t.Fatalf("%q: %v, want %s for a command that runs as written", line, err, code)
				}
				return reject.Data
			}
			reads := func(line, cwd, dir string) {
				if out, err := run(line, cwd); err != nil || !strings.Contains(out, "read from "+filepath.Base(dir)) {
					t.Errorf("%q in %s: %s, err=%v; want the note of %s", line, cwd, out, err, dir)
				}
			}

			const scratchLine = "/bin/cat @scratch/note.txt"
			data := refused(scratchLine, policycode.CommandScratchOperandRetired)
			retired, _ := data["retired_word"].(string)
			successor, _ := data["successor_word"].(string)
			reads(strings.Replace(scratchLine, retired, successor, 1), "$scratch", f.ScratchDir)

			data = refused(`/bin/cat "$gone/note.txt"`, policycode.RootNotAttached)
			offered, _ := data["attached_folder_variables"].([]string)
			dirs := map[string]string{"$root": f.Dir, "$scratch": f.ScratchDir}
			if len(offered) != len(dirs) {
				t.Errorf("the refusal offers %v, want the folders a command can run in: %v", offered, dirs)
			}
			for _, folder := range offered {
				variable, _, _ := strings.Cut(folder, " ")
				reads("/bin/cat ./note.txt", variable, dirs[variable])
			}
		})
	}
}
