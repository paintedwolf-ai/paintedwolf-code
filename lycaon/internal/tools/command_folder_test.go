package tools_test

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

// A chat and its workers name one project folder one way, and two folders
// never share a name.
func TestCommandFolderNamesTheProjectFolder(t *testing.T) {
	first := projectroot.RootRef{ID: "11111111-1111-1111-1111-111111111111", Label: "app", Path: t.TempDir(), IsPrimary: true}
	second := projectroot.RootRef{ID: "22222222-2222-2222-2222-222222222222", Label: "lib", Path: t.TempDir()}
	for name, roots := range map[string][]projectroot.RootRef{"one folder": {first}, "two folders": {first, second}} {
		t.Run(name, func(t *testing.T) {
			chat := tools.ToolContext{Source: tools.InvocationSource{Roots: roots, ActiveRootID: first.ID}}
			worker := chat
			worker.Source.WorkerBranchRoot = t.TempDir()
			seen := map[string]bool{}
			for _, root := range roots {
				for _, rel := range []string{".", "tools", "tools/nested"} {
					var names []string
					for _, caller := range []tools.ToolContext{chat, worker} {
						base, err := tools.CallerRootDir(caller, root)
						testutil.FailErr(t, "resolve the caller's folder", err)
						names = append(names, tools.CommandEgressIdentity(caller, "command", "make", filepath.Join(base, rel)).WorkingDir)
					}
					want := filepath.Join(root.Path, rel)
					if names[0] != want || names[1] != want {
						t.Errorf("%s in %s: chat names %q, worker names %q, want %q", rel, root.Label, names[0], names[1], want)
					}
					if seen[want] {
						t.Errorf("%q names two folders", want)
					}
					seen[want] = true
				}
			}
			outside := t.TempDir()
			if got := tools.CommandEgressIdentity(chat, "command", "make", outside).WorkingDir; got != outside {
				t.Errorf("outside folder = %q, want %q", got, outside)
			}
		})
	}
}
