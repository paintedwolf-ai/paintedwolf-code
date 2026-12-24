package toolhost

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// A scratch path the host gives names the same file as a path argument and in
// command source, whichever accepted spelling it was first given in.
func TestScratchPathTheHostGivesWorksWhereAPathIsTaken(t *testing.T) {
	env := newPipeSemanticsEnv(t)
	var call tools.ToolContext
	env.Configure = func(tc *tools.ToolContext) { call = *tc }
	testutil.FailErr(t, "create folder", os.Mkdir(filepath.Join(env.scratchDir, "sub"), 0o700))
	for _, name := range []string{"plain.txt", "sub/nested.txt", "with space.txt", "@literal.txt"} {
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(env.scratchDir, name), []byte(name), 0o600))
		for _, spelled := range []string{"@scratch/" + name, "$scratch/" + name, "${scratch}/" + name} {
			dest, err := scratch.NormalizeDestination(spelled)
			testutil.FailErr(t, "save_as "+spelled, err)
			args := map[string]any{"command": `cat "` + dest.DisplayPath + `"`}
			if retired, found := commandsurface.FindRetiredScratchOperand(args); found {
				t.Fatalf("command refuses %q, which the host gave for %q", retired.Word, spelled)
			}
			out, err := env.Call(t, t.Context(), args["command"].(string))
			testutil.FailErr(t, "read "+dest.DisplayPath, err)
			if got := decodePipeOutcome(t, out); got.Stdout != name {
				t.Fatalf("command read %q through %q: %+v", name, dest.DisplayPath, got)
			}
			for _, address := range []string{spelled, dest.DisplayPath, filepath.Join(env.scratchDir, name)} {
				resolved, err := projectpaths.ResolveRead(t.Context(), env.Runtime.Boundary, call, address)
				testutil.FailErr(t, "resolve "+address, err)
				content, err := os.ReadFile(resolved.Abs)
				testutil.FailErr(t, "read "+address, err)
				if string(content) != name || resolved.DisplayPath != dest.DisplayPath {
					t.Fatalf("path argument %q names %q as %q, save_as gives %q", address, content, resolved.DisplayPath, dest.DisplayPath)
				}
			}
		}
	}
}
