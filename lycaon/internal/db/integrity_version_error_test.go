package db

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestReadVersionForIncompatibleReportsReadError(t *testing.T) {
	t.Parallel()
	sqlDB, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "closed.db"))
	testutil.FailErr(t, "sql.Open", err)
	testutil.FailErr(t, "sqlDB.Close", sqlDB.Close())

	ver, detail := readVersionForIncompatible(t.Context(), sqlDB, "integrity failed")
	if ver != 0 {
		t.Fatalf("version = %d, want 0 when unreadable", ver)
	}
	if !strings.Contains(detail, "schema version unreadable") {
		t.Fatalf("detail = %q, want schema version unreadable note", detail)
	}
}
