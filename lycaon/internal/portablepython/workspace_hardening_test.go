package portablepython_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/hardening"
	"github.com/lycaon/lycaon/internal/howl/hardening/hardeningtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"modernc.org/sqlite"
	lib "modernc.org/sqlite/lib"
)

// Register the Python route in the shared hardening registry, verify its live
// staged managed connection against F1/F2 checks and controls, and enforce the
// same refusals inside the live guest.
func TestPythonRouteF1F2HardeningAndGuestObservations(t *testing.T) {
	schemaBytes, err := os.ReadFile(filepath.Join("..", "db", "schema.sql"))
	testutil.FailErr(t, "read internal schema.sql", err)
	tables, err := hardeningtest.InternalTablesFromSchema(string(schemaBytes))
	testutil.FailErr(t, "extract internal tables", err)

	route, ok := hardeningtest.LookupRoute(hardening.RoutePython)
	if !ok {
		t.Fatal("python route not registered in shared hardening registry")
	}
	probeDir := t.TempDir()
	probeFile := filepath.Join(probeDir, "probe.db")
	if err := hardeningtest.VerifyRoute(t.Context(), route, tables, probeFile, probeDir); err != nil {
		t.Fatalf("F1/F2 verification failed for python route: %v", err)
	}

	// Failing controls on the live Python route connection.
	live, err := route.Open(t.Context())
	testutil.FailErr(t, "open python route for controls", err)
	t.Cleanup(func() { _ = live.Close() })
	if _, err := sqlite.Limit(live.RawConn, lib.SQLITE_LIMIT_ATTACHED, hardening.MaxAttached+1); err != nil {
		testutil.FailErr(t, "raise SQLITE_LIMIT_ATTACHED", err)
	}
	if err := hardeningtest.CheckLimits(live.RawConn); err == nil {
		t.Fatal("CheckLimits accepted raised SQLITE_LIMIT_ATTACHED on python route")
	}
	if _, err := sqlite.Limit(live.RawConn, lib.SQLITE_LIMIT_ATTACHED, hardening.MaxAttached); err != nil {
		testutil.FailErr(t, "restore SQLITE_LIMIT_ATTACHED", err)
	}
	if _, err := live.RawConn.ExecContext(t.Context(), "PRAGMA trusted_schema=ON"); err != nil {
		testutil.FailErr(t, "enable trusted_schema", err)
	}
	if err := hardeningtest.CheckPragmas(t.Context(), live.RawConn); err == nil {
		t.Fatal("CheckPragmas accepted trusted_schema=ON on python route")
	}

	// Live guest observations inside CPython WASI over the staged connection.
	s := newStagedDatabase(t, true, "CREATE TABLE notes(k INTEGER PRIMARY KEY, v); INSERT INTO notes VALUES(1,'a')")
	guestProbeFile := filepath.Join(t.TempDir(), "guest-probe.db")
	var probes []string
	for _, p := range hardeningtest.FileAccessProbes(guestProbeFile, filepath.Dir(guestProbeFile)) {
		probes = append(probes, fmt.Sprintf("%q", p.SQL))
	}
	for _, sqlStmt := range []string{
		"SELECT load_extension('x')",
		"SELECT random()",
		"SELECT randomblob(4)",
		"SELECT sqlite_compileoption_get(0)",
		"SELECT sqlite_source_id()",
		"SELECT unlikely(1)",
		"CREATE VIRTUAL TABLE temp.bad_vtab USING fts5(x)",
		"PRAGMA trusted_schema=ON",
		"PRAGMA journal_mode=WAL",
	} {
		probes = append(probes, fmt.Sprintf("%q", sqlStmt))
	}
	for _, tbl := range tables[:min(8, len(tables))] {
		probes = append(probes, fmt.Sprintf("%q", "SELECT 1 FROM "+tbl+" LIMIT 1"))
	}
	code := "db = sqlite3.connect(PATH)\n" +
		"for stmt in [" + strings.Join(probes, ", ") + "]:\n" +
		"    try:\n" +
		"        db.execute(stmt)\n" +
		"        raise AssertionError('admitted: ' + stmt)\n" +
		"    except sqlite3.DatabaseError:\n" +
		"        pass\n" +
		"db.close()\n" +
		"print('hardened')\n"
	resp := s.run(t, code)
	if resp.ExitCode != 0 || resp.Stdout != "hardened\n" {
		t.Fatalf("guest hardening probes failed: exit=%d out=%q err=%q stop=%+v", resp.ExitCode, resp.Stdout, resp.Stderr, resp.Stop)
	}
	if _, err := os.Stat(guestProbeFile); !os.IsNotExist(err) {
		t.Fatalf("guest file-access probe touched %s: %v", guestProbeFile, err)
	}
}
