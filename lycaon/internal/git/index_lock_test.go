package git

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

// Git tells an edited file by its size and time, and reads it only when the
// index is not newer. An edit of the same length in the second the file was
// staged is therefore seen by the time of the index alone.
func TestAnEditRightAfterStagingIsCommitted(t *testing.T) {
	t.Parallel()
	for name, opts := range map[string]GitCommitOpts{
		"everything":   {},
		"chosen files": {Paths: []string{"kept.txt"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newChangeScene(t)
			// Without it a changed inode time can give the edit away.
			gittest.Run(t, s.repo, "config", "core.trustctime", "false")
			second := time.Now().Add(-time.Hour).Truncate(time.Second)
			at := func(path string) {
				testutil.FailErr(t, "set time", os.Chtimes(filepath.Join(s.repo, path), second, second))
			}
			s.write(t, "kept.txt", "first\n")
			at("kept.txt")
			gittest.Run(t, s.repo, "add", "--", "kept.txt")
			at(filepath.Join(".git", "index"))
			s.write(t, "kept.txt", "later\n")
			at("kept.txt")

			testutil.FailErr(t, "commit", commit(opts)(t.Context(), s))
			if got := gittest.Run(t, s.repo, "show", "HEAD:kept.txt"); got != "later" && got != "later\n" {
				t.Errorf("the commit holds %q, want what is on disk", got)
			}
		})
	}
}

func TestEveryCopyOfAnIndexKeepsItsTime(t *testing.T) {
	t.Parallel()
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	for name, copyIndex := range map[string]func(*testing.T, string, string) string{
		"to prepare a change": func(t *testing.T, repo, index string) string {
			dest := filepath.Join(t.TempDir(), "index")
			testutil.FailErr(t, "copy", copyIndexFile(index, dest))
			return dest
		},
		"to rehearse a change": func(t *testing.T, repo, index string) string {
			p := &preparedOperation{scratch: t.TempDir()}
			dest := filepath.Join(p.scratch, "index")
			testutil.FailErr(t, "copy", p.copyIndexFile(index, dest))
			return dest
		},
		"to replace the index": func(t *testing.T, repo, index string) string {
			lock, err := lockIndex(repo)
			testutil.FailErr(t, "lock", err)
			defer lock.release()
			prepared := filepath.Join(t.TempDir(), "index")
			testutil.FailErr(t, "prepare", copyIndexFile(index, prepared))
			testutil.FailErr(t, "replace", lock.replaceWith(prepared))
			return index
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newChangeScene(t)
			index := filepath.Join(s.repo, ".git", "index")
			testutil.FailErr(t, "set time", os.Chtimes(index, old, old))
			info, err := os.Stat(copyIndex(t, s.repo, index))
			testutil.FailErr(t, "read copy", err)
			if !info.ModTime().Equal(old) {
				t.Errorf("the copy is from %v, its source from %v", info.ModTime(), old)
			}
		})
	}
}
