package projectpaths

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestMissingReadOnlyDatabaseFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	existing := filepath.Join(dir, "real.db")
	testutil.FailErr(t, "write existing db", os.WriteFile(existing, []byte("sqlite"), 0o600))

	tc := tools.ToolContext{}
	tc.Source.Roots = []projectroot.RootRef{{ID: "r1", Label: "app", Variable: "app", Path: dir, Active: true}}
	tc.Source.ActiveRootID = "r1"
	paths, err := NewProgramPaths(t.Context(), tc, nil, "")
	testutil.FailErr(t, "program paths", err)

	if !MissingReadOnlyDatabaseFile(paths, []string{"-readonly", "missing.db", "SELECT 1"}) {
		t.Error("expected missing.db with -readonly to be detected as missing")
	}
	if MissingReadOnlyDatabaseFile(paths, []string{"-readonly", "real.db", "SELECT 1"}) {
		t.Error("existing real.db must not be treated as missing")
	}
	if MissingReadOnlyDatabaseFile(paths, []string{"missing.db", "SELECT 1"}) {
		t.Error("missing.db without -readonly must not be treated as missing readonly file")
	}
	if MissingReadOnlyDatabaseFile(paths, []string{"-readonly", ":memory:", "SELECT 1"}) {
		t.Error(":memory: must not be treated as missing")
	}
}
