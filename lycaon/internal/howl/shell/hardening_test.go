package shell

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/hardening"
	"github.com/lycaon/lycaon/internal/howl/hardening/hardeningtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"modernc.org/sqlite"
	lib "modernc.org/sqlite/lib"
)

func TestF1F2RegisteredRoutesHardeningAndIsolation(t *testing.T) {
	schemaBytes, err := os.ReadFile(filepath.Join("..", "..", "db", "schema.sql"))
	testutil.FailErr(t, "read internal schema.sql", err)
	tables, err := hardeningtest.InternalTablesFromSchema(string(schemaBytes))
	testutil.FailErr(t, "extract internal tables", err)

	routes, err := hardeningtest.RequireRoutes()
	testutil.FailErr(t, "require registered routes", err)

	probeDir := t.TempDir()
	probeFile := filepath.Join(probeDir, "probe.db")
	for _, route := range routes {
		t.Run(string(route.ID), func(t *testing.T) {
			if err := hardeningtest.VerifyRoute(t.Context(), route, tables, probeFile, probeDir); err != nil {
				t.Fatalf("F1/F2 verification failed: %v", err)
			}
		})
	}
}

func TestF2HardeningControlsFail(t *testing.T) {
	route, ok := hardeningtest.LookupRoute(hardening.RouteSQLite3)
	if !ok {
		t.Fatal("sqlite3 route not registered")
	}
	live, err := route.Open(t.Context())
	testutil.FailErr(t, "open sqlite3 route", err)
	t.Cleanup(func() { _ = live.Close() })

	// Control 1: raising SQLITE_LIMIT_ATTACHED above the table cap fails CheckLimits.
	if _, err := sqlite.Limit(live.RawConn, lib.SQLITE_LIMIT_ATTACHED, hardening.MaxAttached+1); err != nil {
		testutil.FailErr(t, "raise SQLITE_LIMIT_ATTACHED", err)
	}
	if err := hardeningtest.CheckLimits(live.RawConn); err == nil {
		t.Fatal("CheckLimits accepted raised SQLITE_LIMIT_ATTACHED")
	}
	// Restore cap so CheckLimits passes again.
	if _, err := sqlite.Limit(live.RawConn, lib.SQLITE_LIMIT_ATTACHED, hardening.MaxAttached); err != nil {
		testutil.FailErr(t, "restore SQLITE_LIMIT_ATTACHED", err)
	}
	if err := hardeningtest.CheckLimits(live.RawConn); err != nil {
		t.Fatalf("CheckLimits failed after restoring cap: %v", err)
	}

	// Control 2: enabling trusted_schema fails CheckPragmas.
	if _, err := live.RawConn.ExecContext(t.Context(), "PRAGMA trusted_schema=ON"); err != nil {
		testutil.FailErr(t, "enable trusted_schema", err)
	}
	if err := hardeningtest.CheckPragmas(t.Context(), live.RawConn); err == nil {
		t.Fatal("CheckPragmas accepted trusted_schema=ON")
	}
}
