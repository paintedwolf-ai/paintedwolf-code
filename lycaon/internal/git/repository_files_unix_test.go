//go:build !windows

package git_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

// Whoever can write to a project can put anything under the names Git uses.
func TestStatusAndBisectReadOrdinaryFilesOnly(t *testing.T) {
	loose, packed := t.TempDir(), t.TempDir()
	for _, dir := range []string{loose, packed} {
		testutil.FailErr(t, "write a file", os.WriteFile(filepath.Join(dir, "file"), []byte("text\n"), 0o600))
		gittest.InitCommit(t, dir, "first")
		branch := gittest.Run(t, dir, "branch", "--show-current")
		gittest.Run(t, dir, "config", "branch."+strings.TrimSpace(branch)+".remote", ".")
		gittest.Run(t, dir, "config", "branch."+strings.TrimSpace(branch)+".merge", "refs/heads/"+strings.TrimSpace(branch))
	}
	gittest.Run(t, packed, "pack-refs", "--all")
	metadata := filepath.Join(loose, ".git")
	branch, err := git.ReadBranch(loose)
	testutil.FailErr(t, "read the branch", err)
	commit, err := git.ReadHeadSHA(loose)
	testutil.FailErr(t, "read the commit", err)
	for name, content := range map[string]string{
		"BISECT_START": branch + "\n", "BISECT_TERMS": "new\nold\n", "BISECT_NAMES": "'file'\n",
		"BISECT_LOG": "git bisect start\n", "refs/bisect/new": commit + "\n",
	} {
		path := filepath.Join(metadata, filepath.FromSlash(name))
		testutil.FailErr(t, "create the folder", os.MkdirAll(filepath.Dir(path), 0o700))
		testutil.FailErr(t, "write "+name, os.WriteFile(path, []byte(content), 0o600))
	}

	head := func(dir string) func() string {
		return func() string {
			sha, err := git.ReadHeadSHA(dir)
			if err != nil {
				return ""
			}
			return sha
		}
	}
	config := func() string {
		raw, err := gitrepo.File(filepath.Join(metadata, "config")).Read(gitrepo.MaxConfigBytes)
		if err != nil {
			return ""
		}
		return string(raw)
	}
	session := func() string {
		state, err := git.ReadBisect(t.Context(), loose)
		if err != nil || !state.Active {
			return ""
		}
		return state.Bad
	}
	for name, file := range map[string]struct {
		path  string
		limit int64
		read  func() string
	}{
		"HEAD":          {filepath.Join(metadata, "HEAD"), gitrepo.MaxRefBytes, head(loose)},
		"branch":        {filepath.Join(metadata, "refs", "heads", branch), gitrepo.MaxRefBytes, head(loose)},
		"packed refs":   {filepath.Join(packed, ".git", "packed-refs"), 32 << 20, head(packed)},
		"configuration": {filepath.Join(metadata, "config"), gitrepo.MaxConfigBytes, config},
		"bisect start":  {filepath.Join(metadata, "BISECT_START"), gitrepo.MaxConfigBytes, session},
		"bisect terms":  {filepath.Join(metadata, "BISECT_TERMS"), gitrepo.MaxConfigBytes, session},
		"bisect names":  {filepath.Join(metadata, "BISECT_NAMES"), gitrepo.MaxConfigBytes, session},
		"bisect log":    {filepath.Join(metadata, "BISECT_LOG"), gitrepo.MaxConfigBytes, session},
		"bisect commit": {filepath.Join(metadata, "refs", "bisect", "new"), gitrepo.MaxRefBytes, session},
	} {
		t.Run(name, func(t *testing.T) {
			gittest.RequireOrdinaryFile(t, file.path, file.limit, file.read)
		})
	}
}
