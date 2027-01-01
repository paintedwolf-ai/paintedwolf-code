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

// Taking away a whole credential folder takes away every file in it, so it asks
// like the removal of one of them. The answer decides whether it happens.
func TestCredentialFoldersAreAskedAsAWhole(t *testing.T) {
	p := newProgramHost(t, gate.PostureBalanced)
	for command, tc := range map[string]struct {
		cards int
		path  string
	}{
		"rm -r .ssh":           {1, ".ssh/config"},
		"rm -r keys/.gnupg":    {1, "keys/.gnupg/ring"},
		"mv .ssh moved":        {1, ".ssh/config"},
		"mv keys/.gnupg moved": {1, "keys/.gnupg/ring"},
		"rm .ssh/config":       {1, ".ssh/config"},
		"rm keys/ssh/config":   {1, ".ssh/config"},
		"rm keys/ssh":          {0, "keys/ssh"},
		"rm -r a":              {0, "a/saved/one"},
		"mv a moved":           {0, "a/saved/one"},
	} {
		for _, decline := range []bool{false, true} {
			if decline && tc.cards == 0 {
				continue
			}
			t.Run(command+map[bool]string{false: "/approved", true: "/declined"}[decline], func(t *testing.T) {
				folder, s := savedFolder(t, p, command, "")
				for _, path := range []string{".ssh/config", "keys/.gnupg/ring"} {
					testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(filepath.Join(folder, path)), 0o700))
					testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(folder, path), []byte("alpha\n"), 0o600))
				}
				testutil.FailErr(t, "link to the folder", os.Symlink("../.ssh", filepath.Join(folder, "keys", "ssh")))
				plans := answerEveryCard(t, s, decline, func() {})
				if len(plans) != tc.cards {
					t.Errorf("%d approvals, want %d: %v", len(plans), tc.cards, asked(plans))
				}
				if _, err := os.Lstat(filepath.Join(folder, filepath.FromSlash(tc.path))); (err == nil) != decline {
					t.Errorf("declined = %t, and %s: %v", decline, tc.path, err)
				}
			})
		}
	}
}

// No answer opens repository metadata or the recovery store to a command that
// writes files, so a person is not asked about such a write.
func TestAWriteNoAnswerOpensIsRefusedWithoutACard(t *testing.T) {
	p := newProgramHost(t, gate.PostureBalanced)
	for _, command := range []string{
		"cp plain.txt .git/hooks/pre-commit", "cp plain.txt linked/hooks/pre-commit", "echo x > .git/config", "mv plain.txt .git/hooks/pre-commit",
		"cp plain.txt .paintedwolf/recovery/x",
	} {
		t.Run(command, func(t *testing.T) {
			folder, s := savedFolder(t, p, command, "  - {category: path, pattern: '**', effect: ask}\n")
			testutil.FailErr(t, "create hooks", os.MkdirAll(filepath.Join(folder, ".git", "hooks"), 0o755))
			testutil.FailErr(t, "link to the metadata", os.Symlink(".git", filepath.Join(folder, "linked")))
			for _, plan := range allowEveryCard(t, s) {
				for _, change := range plan.Presentation.FileChanges {
					t.Errorf("asked to change %s", change.Path)
				}
				for _, subject := range plan.PathSubjects {
					if strings.Contains(subject.Path, "hooks") || strings.Contains(subject.Path, "recovery") {
						t.Errorf("asked about %s", subject.Path)
					}
				}
			}
			for _, path := range []string{".git/hooks/pre-commit", ".git/config", ".paintedwolf/recovery/x"} {
				if _, err := os.Lstat(filepath.Join(folder, filepath.FromSlash(path))); err == nil {
					t.Errorf("%s was written", path)
				}
			}
		})
	}
}

// Repository metadata and the recovery store stay as they are under every name
// that leads to them, whatever is answered and whatever writes. Git alone keeps
// its own files. Through a link to an ordinary folder a file can be removed.
func TestNoNameOpensAPrivateFileForAChange(t *testing.T) {
	p := newProgramHost(t, gate.PostureBalanced)
	writes := map[string]string{
		"rm": "rm DIR/file", "rm -r": "rm -r DIR/sub", "move over": "mv plain.txt DIR/file", "move in": "mv plain.txt DIR/new", "move out": "mv DIR/file moved",
		"copy over": "cp plain.txt DIR/file", "copy in": "cp plain.txt DIR/new", "redirect": "echo beta > DIR/file", "append": "echo beta >> DIR/file",
		"tee": "echo beta | tee DIR/file", "sed": "sed -i s/alpha/beta/ DIR/file", "touch": "touch DIR/new", "mode": "chmod 755 DIR/file",
		"mkdir": "mkdir DIR/new", "link": "ln -s ../plain.txt DIR/new", "gzip": "gzip DIR/file", "patch": "patch -p0 < change.diff",
		"git mv": "git mv plain.txt DIR/new", "git rm": "git rm -f DIR/file", "git apply": "git apply -p0 change.diff",
		"python": "", "python removal": "",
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
					switch name {
					case "python":
						call.Name, call.Args = "python", map[string]any{"code": "open('" + dir + "/file', 'w').write('beta')"}
					case "python removal":
						call.Name, call.Args = "python", map[string]any{"code": "import os\nos.remove('" + dir + "/file')"}
					}
					s := p.withClientAt(t, project, llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{
						Pattern: "run the program", ToolCalls: []llm.MockToolCall{call}, FollowUpText: "Done.",
					}}}), wire.CreateSessionRequest{}, "")
					s.h.SeedProgress(t, t.Context(), s.session)
					before := treeEntries(t, filepath.Join(project, filepath.FromSlash(folder)))
					allowEveryCard(t, s)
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
