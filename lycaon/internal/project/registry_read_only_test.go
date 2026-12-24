//go:build unix

package project_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Reading projects works whatever the configuration folder allows, and leaves it as it is.
func TestReadingProjectsLeavesTheConfigurationFolderAlone(t *testing.T) {
	registry := project.NewSQLRegistry(testdbfixture.Open(t, "project.db"))
	created, err := projecttest.CreateWithRoot(t.Context(), registry, t.TempDir())
	testutil.FailErr(t, "create project", err)
	read := func(t *testing.T) {
		t.Helper()
		projects, err := registry.List(t.Context())
		if err != nil || len(projects) != 1 {
			t.Fatalf("list = %+v, %v; want the project", projects, err)
		}
		_, err = registry.Get(t.Context(), created.ID)
		testutil.FailErr(t, "get project", err)
	}

	t.Run("missing", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "config")
		t.Setenv(configdir.EnvConfigDir, dir)
		read(t)
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("configuration folder after reading: %v, want it still missing", err)
		}
	})
	t.Run("read-only", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "make the folder read-only", os.Chmod(dir, 0o500)) //nolint:gosec // A directory needs its search bit.
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })                         //nolint:gosec // Restores the fixture for removal.
		t.Setenv(configdir.EnvConfigDir, dir)
		read(t)
		info, err := os.Stat(dir)
		testutil.FailErr(t, "stat the folder", err)
		entries, err := os.ReadDir(dir)
		testutil.FailErr(t, "read the folder", err)
		if info.Mode().Perm() != 0o500 || len(entries) != 0 {
			t.Errorf("configuration folder after reading: mode %o with %d entries, want 500 with none", info.Mode().Perm(), len(entries))
		}
	})
}
