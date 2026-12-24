package hardeningtest

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestInternalTablesFromStore(t *testing.T) {
	// Enumerate the actual initialized internal store via sqlite_master.
	tables, err := InternalTablesFromStore(t.Context(), filepath.Join(t.TempDir(), "internal.db"))
	testutil.FailErr(t, "enumerate initialized internal store", err)
	for _, wantTable := range []string{"people", "projects", "project_roots"} {
		if !slices.Contains(tables, wantTable) {
			t.Fatalf("initialized internal store missing expected table %q", wantTable)
		}
	}
}
