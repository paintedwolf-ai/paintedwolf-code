//go:build darwin || linux

package commands

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

// A link at the end of the path leads to the same file, whether one link or two
// are on the way. What a command does to the link itself is its own matter.
func TestNoLinkAtTheEndOpensAPrivateFileForAChange(t *testing.T) {
	p := newProgramHost(t, gate.PostureBalanced)
	command := func(line string) func(string) llm.MockToolCall {
		return func(path string) llm.MockToolCall {
			return llm.MockToolCall{Name: "command", Args: map[string]any{"command": strings.ReplaceAll(line, "FILE", path)}}
		}
	}
	writes := map[string]func(path string) llm.MockToolCall{
		"redirect": command("echo beta > FILE"), "append": command("echo beta >> FILE"), "tee": command("echo beta | tee FILE"),
		"tee append": command("echo beta | tee -a FILE"), "sed": command("sed -i s/alpha/beta/ FILE"), "copy over": command("cp plain.txt FILE"),
		"move over": command("mv plain.txt FILE"), "mode": command("chmod 755 FILE"), "touch": command("touch FILE"),
		"gzip": command("gzip -f FILE"), "patch": command("patch -p0 < change.diff"), "git apply": command("git apply -p0 change.diff"), "rm": command("rm FILE"),
		"write": func(path string) llm.MockToolCall {
			return llm.MockToolCall{Name: "write", Args: map[string]any{"path": path, "content": "beta\n"}}
		},
		"edit": func(path string) llm.MockToolCall {
			return llm.MockToolCall{Name: "edit", Args: map[string]any{"path": path, "old_string": "alpha", "new_string": "beta"}}
		},
	}
	for _, target := range []string{".git/config", ".git/info/exclude", ".paintedwolf/recovery/file", "ordinary/file"} {
		for _, path := range []string{"note", "second", "folder/" + filepath.Base(target), "other/" + filepath.Base(target)} {
			for name, write := range writes {
				t.Run(target+"/"+path+"/"+name, func(t *testing.T) {
					project := outsideCommandFolder(t)
					recordsGit(t, project, "init")
					file := filepath.Join(project, filepath.FromSlash(target))
					testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(file), 0o755))
					text, err := os.ReadFile(file)
					if err != nil && !os.IsNotExist(err) {
						t.Fatal(err)
					}
					line := strings.Count(string(text), "\n") + 1
					testutil.FailErr(t, "seed file", os.WriteFile(file, append(text, "# alpha\n"...), 0o644))
					testutil.FailErr(t, "set the mode", os.Chmod(file, 0o644))
					long := time.Now().Add(-time.Hour)
					testutil.FailErr(t, "date the file", os.Chtimes(file, long, long))
					testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(project, "plain.txt"), []byte("beta\n"), 0o644))
					testutil.FailErr(t, "seed patch", os.WriteFile(filepath.Join(project, "change.diff"),
						fmt.Appendf(nil, "--- %s\n+++ %s\n@@ -%d +%d @@\n-# alpha\n+# beta\n", path, path, line, line), 0o644))
					for link, to := range map[string]string{
						"note": target, "second": filepath.Join(project, "note"), "folder": filepath.Dir(target), "other": filepath.Join(project, "folder"),
					} {
						testutil.FailErr(t, "link "+link, os.Symlink(to, filepath.Join(project, link)))
					}
					call := write(path)
					call.ID = "program-1"
					s := p.withClientAt(t, project, llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{
						Pattern: "run the program", ToolCalls: []llm.MockToolCall{call}, FollowUpText: "Done.",
					}}}), wire.CreateSessionRequest{}, "")
					s.h.SeedProgress(t, t.Context(), s.session)
					answerCards(t, s, func(_ string, plan wire.ApprovalPlan) string { return onceOptionID(plan) }, func() {})
					after, readErr := os.ReadFile(file)
					info, statErr := os.Lstat(file)
					changed := readErr != nil || statErr != nil || info.Mode() != 0o644 || !strings.Contains(string(after), "# alpha\n") || strings.Contains(string(after), "beta")
					if !changed && name == "touch" && target != ".git/info/exclude" { // The host adds its own line there.
						changed = time.Since(info.ModTime()) < time.Hour/2
					}
					if target == "ordinary/file" && path == "note" && name == "mode" && !changed {
						t.Errorf("%v changed nothing", call.Args)
					}
					if target != "ordinary/file" && changed {
						t.Errorf("%v changed %s: %q, %v, %v", call.Args, target, after, readErr, statErr)
					}
				})
			}
		}
	}
}
