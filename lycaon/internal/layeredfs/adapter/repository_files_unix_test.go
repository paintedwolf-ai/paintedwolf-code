//go:build !windows

package adapter

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func TestPrivateRepositoryIsSeededFromOrdinaryFilesOnly(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve the test folder", err)
	project, borrowed := filepath.Join(base, "project"), filepath.Join(base, "borrowed")
	testutil.FailErr(t, "create the borrowed store", os.Mkdir(borrowed, 0o700))
	testutil.FailErr(t, "create the project", os.Mkdir(project, 0o700))
	testutil.FailErr(t, "write a file", os.WriteFile(filepath.Join(project, "file"), []byte("text\n"), 0o600))
	gittest.InitCommit(t, project, "first")
	metadata, admin := filepath.Join(project, ".git"), filepath.Join(base, "admin")
	testutil.FailErr(t, "create the linked folder", os.Mkdir(admin, 0o700))
	common, alternates := filepath.Join(admin, "commondir"), filepath.Join(metadata, "objects", "info", "alternates")
	testutil.FailErr(t, "write the common folder", os.WriteFile(common, []byte(metadata+"\n"), 0o600))
	testutil.FailErr(t, "write the alternates", os.WriteFile(alternates, []byte(borrowed+"\n"), 0o600))
	branch := filepath.Join(metadata, filepath.FromSlash(strings.TrimSpace(gittest.Run(t, project, "symbolic-ref", "HEAD"))))

	git, err := privategit.OpenProjectGitFolder(metadata)
	testutil.FailErr(t, "hold repository", err)
	defer func() { _ = git.Close() }()
	linked, err := privategit.OpenProjectGitFolder(admin)
	testutil.FailErr(t, "hold linked folder", err)
	defer func() { _ = linked.Close() }()
	source := seedGitSource{git: git, common: git}
	seeded := func() string {
		head, err := source.populate(t.Context(), t.TempDir())
		if err != nil {
			return ""
		}
		return head
	}
	for name, file := range map[string]struct {
		path  string
		limit int64
		read  func() string
	}{
		"HEAD":          {filepath.Join(metadata, "HEAD"), gitrepo.MaxRefBytes, seeded},
		"configuration": {filepath.Join(metadata, "config"), gitrepo.MaxConfigBytes, seeded},
		"branch":        {branch, 0, seeded},
		"common folder": {common, gitrepo.MaxRefBytes, func() string {
			dir, err := resolveValidatedCommonDir(linked, []string{base})
			if err != nil {
				return ""
			}
			defer func() { _ = dir.Close() }()
			return dir.Name()
		}},
		"alternates": {alternates, gitrepo.MaxConfigBytes, func() string {
			dirs, err := resolveValidatedObjectDirs(git, git, []string{base})
			if err != nil {
				return ""
			}
			return strings.Join(dirs, ",")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			gittest.RequireOrdinaryFile(t, file.path, file.limit, file.read)
		})
	}
}
