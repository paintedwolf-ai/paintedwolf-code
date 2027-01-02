package gittest

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// NewWorkdir makes dir another checkout of source as git-new-workdir does: with a
// HEAD and an index of its own and links to all shared storage.
func NewWorkdir(t testing.TB, source, dir string) {
	t.Helper()
	from, to := filepath.Join(source, ".git"), filepath.Join(dir, ".git")
	testutil.FailErr(t, "create Git directory", os.MkdirAll(filepath.Join(to, "logs"), 0o750))
	for _, name := range []string{"config", "refs", "logs/refs", "objects", "info", "hooks", "packed-refs", "remotes", "rr-cache", "svn"} {
		testutil.FailErr(t, "link "+name, os.Symlink(filepath.Join(from, name), filepath.Join(to, name)))
	}
	head, err := os.ReadFile(filepath.Join(from, "HEAD"))
	testutil.FailErr(t, "read HEAD", err)
	testutil.FailErr(t, "write HEAD", os.WriteFile(filepath.Join(to, "HEAD"), head, 0o600)) // #nosec G703 -- the parent test names its own temporary workdir.
	Run(t, dir, "reset", "--hard")
}
