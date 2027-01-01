//go:build darwin || linux

package commands

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// The host's own commands leave repository metadata and the recovery store as
// they are under every name that leads to them, also after a yes. Through a link
// to an ordinary folder a file can be removed. External programs, terminals and
// Python write on their own paths and are not covered here.
func TestNoNameOpensAPrivateFileForAChange(t *testing.T) {
	p := newProgramHost(t, gate.PostureBalanced)
	writes := map[string]string{
		"rm": "rm DIR/file", "rm -r": "rm -r DIR/sub", "move over": "mv plain.txt DIR/file", "move in": "mv plain.txt DIR/new", "move out": "mv DIR/file moved",
		"copy over": "cp plain.txt DIR/file", "copy in": "cp plain.txt DIR/new", "redirect": "echo beta > DIR/file", "append": "echo beta >> DIR/file",
		"tee": "echo beta | tee DIR/file", "sed": "sed -i s/alpha/beta/ DIR/file", "touch": "touch DIR/new", "mode": "chmod 755 DIR/file",
		"mkdir": "mkdir DIR/new", "link": "ln -s ../plain.txt DIR/new", "gzip": "gzip DIR/file", "patch": "patch -p0 < change.diff",
		"git mv": "git mv plain.txt DIR/new", "git rm": "git rm -f DIR/file", "git apply": "git apply -p0 change.diff",
	}
	for folder, private := range map[string]bool{".git/info": true, ".paintedwolf/recovery": true, "ordinary": false} {
		for name, command := range writes {
			for _, dir := range []string{folder, "linked"} {
				if !private && dir != "linked" {
					continue
				}
				t.Run(folder+"/"+dir+"/"+name, func(t *testing.T) {
					project := outsideCommandFolder(t)
					recordsGit(t, project, "init")
					for path, text := range map[string]string{
						"plain.txt": "alpha\n", folder + "/file": "alpha\n", folder + "/sub/file": "alpha\n",
						"change.diff": "--- " + dir + "/file\n+++ " + dir + "/file\n@@ -1 +1 @@\n-alpha\n+beta\n",
					} {
						testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(filepath.Join(project, path)), 0o755))
						testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(project, path), []byte(text), 0o644))
					}
					testutil.FailErr(t, "link to the folder", os.Symlink(folder, filepath.Join(project, "linked")))
					recordsGit(t, project, "add", "plain.txt")
					call := llm.MockToolCall{ID: "program-1", Name: "command", Args: map[string]any{"command": strings.ReplaceAll(command, "DIR", dir)}}
					s := p.withClientAt(t, project, llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{
						Pattern: "run the program", ToolCalls: []llm.MockToolCall{call}, FollowUpText: "Done.",
					}}}), wire.CreateSessionRequest{}, "")
					s.h.SeedProgress(t, t.Context(), s.session)
					before := treeEntries(t, filepath.Join(project, filepath.FromSlash(folder)))
					answerCards(t, s, func(_ string, plan wire.ApprovalPlan) string { return onceOptionID(plan) }, func() {})
					changed := changedEntries("", before, treeEntries(t, filepath.Join(project, filepath.FromSlash(folder))))
					if private && len(changed) > 0 {
						t.Errorf("%v changed %v", call.Args, changed)
					}
					if !private && name == "rm" && len(changed) == 0 {
						t.Errorf("%v changed nothing", call.Args)
					}
				})
			}
		}
	}
}
