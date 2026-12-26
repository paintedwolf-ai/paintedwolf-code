package adapter

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func TestCopiedMetadataReportsEveryFailedRead(t *testing.T) {
	dir := t.TempDir()
	testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(dir, "file"), []byte("base"), 0o644))
	gittest.InitCommit(t, dir, "base")
	gittest.Run(t, dir, "pack-refs", "--all")
	gittest.Run(t, dir, "update-ref", "--create-reflog", "refs/stash", "HEAD")
	gittest.Run(t, dir, "update-index", "--split-index")
	source := filepath.Join(dir, ".git")
	info := filepath.Join(source, "info")
	testutil.FailErr(t, "create info", os.MkdirAll(info, 0o755))
	testutil.FailErr(t, "exclude private files", os.WriteFile(filepath.Join(info, "exclude"), []byte("private\n"), 0o644))

	stage := t.TempDir()
	_, err := populateSanitizedPrivateGitMetadata(source, source, stage)
	testutil.FailErr(t, "seed private repository", err)
	// Deny each real input that supplied a file in the successful copy.
	err = filepath.WalkDir(stage, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		rel, err := filepath.Rel(stage, path)
		if err != nil {
			return err
		}
		t.Run(rel, func(t *testing.T) {
			input := filepath.Join(source, rel)
			stat, err := os.Stat(input)
			testutil.FailErr(t, "stat original", err)
			testutil.FailErr(t, "deny read", os.Chmod(input, 0))
			t.Cleanup(func() { testutil.FailErr(t, "restore mode", os.Chmod(input, stat.Mode().Perm())) })
			if f, err := os.Open(input); err == nil {
				_ = f.Close()
				// Privileged users can read mode 000. A link loop denies them too.
				saved := filepath.Join(t.TempDir(), "original")
				testutil.FailErr(t, "hold original", os.Rename(input, saved))
				t.Cleanup(func() {
					testutil.FailErr(t, "remove link", os.Remove(input))
					testutil.FailErr(t, "restore original", os.Rename(saved, input))
				})
				testutil.FailErr(t, "make link loop", os.Symlink(filepath.Base(input), input))
			} else if !errors.Is(err, fs.ErrPermission) {
				t.Fatalf("deny read of %s: %v", rel, err)
			}
			_, err = populateSanitizedPrivateGitMetadata(source, source, t.TempDir())
			var failed *fs.PathError
			if !errors.As(err, &failed) || (failed.Path != rel && failed.Path != input) {
				t.Fatalf("copy without %q returned %v", rel, err)
			}
		})
		return nil
	})
	testutil.FailErr(t, "walk seeded metadata", err)
}
