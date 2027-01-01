//go:build darwin || linux

package commands

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/testutil"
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
// that leads to them, whatever is answered.
func TestNoNameOpensAPrivateFileForRemoval(t *testing.T) {
	p := newProgramHost(t, gate.PostureBalanced)
	for _, command := range []string{
		"rm .git/config", "rm linked/config", "rm -r linked/hooks",
		"rm .paintedwolf/recovery/x", "rm kept/x", "rm deep/recovery/x",
	} {
		t.Run(command, func(t *testing.T) {
			folder, s := savedFolder(t, p, command, "")
			private := []string{".git/config", ".git/hooks/pre-commit", ".paintedwolf/recovery/x"}
			for _, path := range private {
				testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(filepath.Join(folder, path)), 0o755))
				testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(folder, path), []byte("alpha\n"), 0o600))
			}
			for name, target := range map[string]string{"linked": ".git", "kept": ".paintedwolf/recovery", "deep": ".paintedwolf"} {
				testutil.FailErr(t, "link to the folder", os.Symlink(target, filepath.Join(folder, name)))
			}
			allowEveryCard(t, s)
			for _, path := range private {
				if _, err := os.Lstat(filepath.Join(folder, filepath.FromSlash(path))); err != nil {
					t.Errorf("%s: %v", path, err)
				}
			}
		})
	}
}
