package records_test

import (
	"cmp"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	scanrecords "github.com/lycaon/lycaon/internal/scan/records"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordtest"
)

const releasedFolder = "/repo/released"

// earlierPass seeds pass-0, which finished before pass-1.
const earlierPass = `
		INSERT INTO security_full_passes (id, canonical_path, scanners_json, trigger, requested_at, started_at)
		VALUES ('pass-0', '` + releasedFolder + `', '["opengrep"]', 'manual', '2026-10-20T13:00:00Z', '2026-10-20T13:00:01Z');
		INSERT INTO security_assessments (id, canonical_path, source_snapshot_id, required_scanners_json, is_complete, target_kind, trigger, created_at)
		VALUES ('pass-0', '` + releasedFolder + `', 'snap-0', '["opengrep"]', 1, 'full', 'manual', '2026-10-20T13:00:01Z');
		INSERT INTO code_scans (id, canonical_path, categories_json, scanner_id, status, created_at, completed_at, source_snapshot_id, reuse_key)
		VALUES ('scan-0', '` + releasedFolder + `', '[]', 'opengrep', 'complete', '2026-10-20T13:00:01Z', '2026-10-20T13:00:09Z', 'snap-0', 'reuse-0');
		INSERT INTO assessment_scan_bindings VALUES ('pass-0', 'scan-0', '2026-10-20T13:00:01Z');
		INSERT INTO scan_run_facts (scan_id, assessment_id, target_kind, execution_manifest_json, execution_fingerprint, fingerprint_scheme, coverage_status, finding_set_id)
		VALUES ('scan-0', 'pass-0', 'full', '{}', 'exec-1', 'scheme-1', 'complete', 'set-0');
		INSERT INTO scan_finding_sets (id, scan_id, canonical_path, scanner_id, source_snapshot_id, execution_fingerprint, fingerprint_scheme, coverage_status, created_at)
		VALUES ('set-0', 'scan-0', '` + releasedFolder + `', 'opengrep', 'snap-0', 'exec-1', 'scheme-1', 'complete', '2026-10-20T13:00:09Z');
		INSERT INTO scan_finding_entries VALUES ('set-0', 0, '{"rule_id":"rule.old","level":"high","message":"unsafe","fingerprints":{"primary":"fp-0"},"tool":{"driver_id":"opengrep","name":"opengrep"},"locations":[{"uri":"pkg/old.go","start_line":2}]}');`

// upgradedPassStore upgrades a released store that holds one full pass with one
// finding over releasedFolder, after seed changed what the store says of it.
func upgradedPassStore(t *testing.T, seed string) (*scanbase.SQLStore, scanrecords.RootScope) {
	t.Helper()
	upgraded, scope := upgradedPassDB(t, seed)
	return scanbase.NewSQLStore(upgraded), scope
}

func upgradedPassDB(t *testing.T, seed string) (*db.Store, scanrecords.RootScope) {
	t.Helper()
	raw, err := os.ReadFile("../../../testdata/upgrade-corpus/1.0.2/store.db")
	testutil.FailErr(t, "read released store", err)
	path := filepath.Join(t.TempDir(), "store.db")
	testutil.FailErr(t, "copy released store", os.WriteFile(path, raw, 0o600))
	released, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open released store", err)
	_, err = released.ExecContext(t.Context(), `
		UPDATE project_roots SET path = '`+releasedFolder+`';
		INSERT INTO security_full_passes (id, canonical_path, scanners_json, trigger, requested_at, started_at)
		VALUES ('pass-1', '`+releasedFolder+`', '["opengrep"]', 'manual', '2026-10-21T00:00:00Z', '2026-10-21T00:00:01Z');
		INSERT INTO security_assessments (id, canonical_path, source_snapshot_id, required_scanners_json, is_complete, target_kind, trigger, created_at)
		VALUES ('pass-1', '`+releasedFolder+`', 'snap-1', '["opengrep"]', 1, 'full', 'manual', '2026-10-21T00:00:01Z');
		INSERT INTO code_scans (id, canonical_path, categories_json, scanner_id, status, created_at, completed_at, source_snapshot_id, reuse_key)
		VALUES ('scan-1', '`+releasedFolder+`', '[]', 'opengrep', 'complete', '2026-10-21T00:00:01Z', '2026-10-21T00:00:09Z', 'snap-1', 'reuse-1');
		INSERT INTO assessment_scan_bindings VALUES ('pass-1', 'scan-1', '2026-10-21T00:00:01Z');
		INSERT INTO scan_run_facts (scan_id, assessment_id, target_kind, execution_manifest_json, execution_fingerprint, fingerprint_scheme, coverage_status, finding_set_id)
		VALUES ('scan-1', 'pass-1', 'full', '{}', 'exec-1', 'scheme-1', 'complete', 'set-1');
		INSERT INTO scan_finding_sets (id, scan_id, canonical_path, scanner_id, source_snapshot_id, execution_fingerprint, fingerprint_scheme, coverage_status, created_at)
		VALUES ('set-1', 'scan-1', '`+releasedFolder+`', 'opengrep', 'snap-1', 'exec-1', 'scheme-1', 'complete', '2026-10-21T00:00:09Z');
		INSERT INTO scan_finding_entries VALUES ('set-1', 0, '{"rule_id":"rule.sql","level":"high","message":"unsafe","fingerprints":{"primary":"fp-1"},"tool":{"driver_id":"opengrep","name":"opengrep"},"locations":[{"uri":"pkg/db.go","start_line":4}]}');
		`+seed)
	testutil.FailErr(t, "seed released scan", err)
	testutil.FailErr(t, "close released store", released.Close())
	testutil.FailErr(t, "upgrade", db.UpgradeStaged(t.Context(), path))
	upgraded := testdbfixture.OpenPath(t, path)

	scope := scanrecords.RootScope{Readable: allPaths, CanonicalPath: releasedFolder}
	testutil.FailErr(t, "read project folder", upgraded.QueryRowContext(t.Context(),
		`SELECT id, project_id FROM project_roots WHERE label = 'seed-project'`).Scan(&scope.RootID, &scope.ProjectID))
	scope.RootIncarnation = project.Root{ID: scope.RootID, Path: releasedFolder}.Incarnation()
	return upgraded, scope
}

func readReleasedPass(t *testing.T, seed string) (map[string]string, []recordrelations.CoverageEntry) {
	t.Helper()
	store, scope := upgradedPassStore(t, seed)
	prov := &scanrecords.Provider{Coordinator: scanbase.NewCoordinator(store, nil, nil), Passes: store.FullPasses}
	readers := &recordrelations.Readers{}
	prov.BindRoot(readers, scope, "session")
	got := map[string]string{}
	var gaps []recordrelations.CoverageEntry
	prov.BindSession(readers, sessionScope(scanrecords.SessionSummaryScope{ProjectID: scope.ProjectID, SessionID: "session", Authorized: true, Folders: []scanfindings.InventoryScope{{RootPath: releasedFolder}}}))
	for _, query := range append(slices.Clone(releasedPassQueries), releasedStatusQuery) {
		out, res, err := recordtest.Query(t.Context(), readers, query == releasedStatusQuery, query)
		testutil.FailErr(t, query, err)
		got[query] = out
		for _, entry := range res.Coverage {
			entry.Relation = ""
			gaps = append(gaps, entry)
		}
	}
	return got, gaps
}

// A pass without a known project is not summed up for any one project. Its
// folder was scanned, so the counts lack only that history.
const releasedStatusQuery = "SELECT count(DISTINCT pass_id) FROM scan_status WHERE open_count >= 0"

var releasedPassQueries = []string{
	"SELECT pass_id FROM scan_passes",
	"SELECT pass_id FROM scan_latest_attempt",
	"SELECT scan_id FROM scan_runs",
	"SELECT scan_id, fingerprint FROM scan_findings",
	"SELECT count(*) > 0 FROM scan_totals('scan-1')",
	"SELECT count(*) > 0 FROM scan_totals_for_pass('pass-1')",
	"SELECT scan_id FROM scan_groups",
	"SELECT count(*) FROM scan_coverage",
}

// Scans made before passes recorded their folders' identity stay readable.
func TestReleasedPassStaysVisible(t *testing.T) {
	want := []string{"pass-1", "pass-1", "scan-1", "scan-1|fp-1", "1", "1", "scan-1", "0"}
	for _, tc := range []struct {
		name, seed string
		certain    bool
	}{
		{name: "one project at the folder", certain: true},
		{name: "two projects at the folder", seed: `
			INSERT INTO projects (id, name, last_opened_at, created_at) VALUES ('other', 'other', '2026-10-20T00:00:00Z', '2026-10-20T00:00:00Z');
			INSERT INTO project_roots (id, project_id, path, label, is_primary, added_at) VALUES ('other-root', 'other', '` + releasedFolder + `', 'other', 1, '2026-10-20T00:00:00Z');`},
		{name: "folder attached after the pass", seed: `UPDATE project_roots SET added_at = '2026-10-22T00:00:00Z';`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, gaps := readReleasedPass(t, tc.seed)
			for i, query := range releasedPassQueries {
				if got[query] != want[i] {
					t.Errorf("%s = %q, want %q", query, got[query], want[i])
				}
			}
			wantStatus, wantGaps := "0", len(releasedPassQueries)+1
			if tc.certain {
				wantStatus, wantGaps = "1", 0
			}
			if got[releasedStatusQuery] != wantStatus {
				t.Errorf("%s = %q, want %q", releasedStatusQuery, got[releasedStatusQuery], wantStatus)
			}
			if tc.certain {
				if len(gaps) != 0 {
					t.Fatalf("gaps for a pass whose folder is certain: %+v", gaps)
				}
				return
			}
			if len(gaps) != wantGaps || slices.ContainsFunc(gaps, func(e recordrelations.CoverageEntry) bool {
				return e.Reason != recordrelations.ReasonUnrecordedHistory || e.Count != 1
			}) {
				t.Fatalf("gaps = %+v, want one unrecorded pass from each relation", gaps)
			}
		})
	}
}

// Comparing two released scans finds what changed between them and names both
// passes when their folder is not certain. The released store's folder was
// attached at 12:46 on 20 October, before both.
func TestReleasedScansCompare(t *testing.T) {
	for _, tc := range []struct {
		name, seed string
		uncertain  int64
	}{
		{"folder known", earlierPass, 0},
		{"folder attached after both passes", earlierPass + `UPDATE project_roots SET added_at = '2026-10-22T00:00:00Z';`, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, scope := upgradedPassStore(t, tc.seed)
			readers := &recordrelations.Readers{}
			(&scanrecords.Provider{Coordinator: scanbase.NewCoordinator(store, nil, nil), Passes: store.FullPasses}).BindRoot(readers, scope, "session")
			out, res, err := recordtest.Query(t.Context(), readers, false,
				"SELECT change_kind, fingerprint FROM scan_comparison WHERE new_scan_id = 'scan-1' AND old_scan_id = 'scan-0' ORDER BY 1")
			testutil.FailErr(t, "compare released scans", err)
			if got := strings.Fields(out); !slices.Equal(got, []string{"new|fp-1", "resolved|fp-0"}) {
				t.Errorf("comparison = %q", got)
			}
			var uncertain int64
			for _, gap := range res.Coverage {
				if gap.Reason != recordrelations.ReasonUnrecordedHistory {
					t.Errorf("unexpected gap %+v", gap)
				}
				uncertain += gap.Count
			}
			if uncertain != tc.uncertain {
				t.Errorf("gaps = %+v, want %d uncertain passes", res.Coverage, tc.uncertain)
			}
		})
	}
}

// Another folder's project does not see the pass, whether its folder is known or not.
func TestReleasedPassStaysInItsFolder(t *testing.T) {
	store, scope := upgradedPassStore(t, `UPDATE project_roots SET added_at = '2026-10-22T00:00:00Z';`)
	scope.CanonicalPath = "/repo/elsewhere"
	readers := &recordrelations.Readers{}
	(&scanrecords.Provider{Coordinator: scanbase.NewCoordinator(store, nil, nil), Passes: store.FullPasses}).BindRoot(readers, scope, "session")
	for _, query := range releasedPassQueries[:4] {
		out, res, err := recordtest.Query(t.Context(), readers, false, query)
		testutil.FailErr(t, query, err)
		// All that is known about that folder is that nothing scanned it.
		if strings.TrimSpace(out) != "" || slices.ContainsFunc(res.Coverage, func(gap recordrelations.CoverageEntry) bool { return gap.Reason != recordrelations.ReasonNotStarted }) {
			t.Fatalf("%s = %q with %+v in another folder", query, out, res.Coverage)
		}
	}
}

// One damaged pass is named as unreadable, and every other pass keeps its answer.
func TestADamagedPassLeavesTheOthersReadable(t *testing.T) {
	const (
		passes  = "SELECT group_concat(pass_id) FROM (SELECT pass_id FROM scan_passes ORDER BY pass_id)"
		current = "SELECT pass_id FROM scan_current_assessment"
		latest  = "SELECT pass_id FROM scan_latest_attempt"
		totals  = "SELECT SUM(finding_count) FROM scan_totals_for_pass('pass-1')"
		found   = "SELECT group_concat(fingerprint) FROM (SELECT fingerprint FROM scan_findings ORDER BY 1)"
		counts  = "SELECT group_concat(pass_id || '=' || n) FROM (SELECT pass_id, COALESCE(SUM(open_count), 'unknown') AS n FROM scan_status GROUP BY pass_id ORDER BY pass_id)"
	)
	queries := []string{passes, current, latest, totals, found, counts}
	type answer struct {
		rows string
		gap  bool
		// scan is set where the answer names the damaged scan, not its pass.
		scan string
	}
	for _, tc := range []struct {
		name, damage, pass string
		want               map[string]answer
	}{
		{"date of an older scan", `UPDATE code_scans SET completed_at = 'yesterday' WHERE id = 'scan-0'`, "pass-0", map[string]answer{
			passes: {"pass-0,pass-1", true, ""}, current: {"pass-1", false, ""}, latest: {"pass-1", false, ""},
			totals: {"1", false, ""}, found: {"fp-0,fp-1", true, "scan-0"}, counts: {"pass-0=unknown,pass-1=1", true, ""},
		}},
		{"date of the newest scan", `UPDATE code_scans SET created_at = 'yesterday' WHERE id = 'scan-1'`, "pass-1", map[string]answer{
			passes: {"pass-0,pass-1", true, ""}, current: {"pass-1", true, ""}, latest: {"pass-1", true, ""},
			totals: {"1", true, ""}, found: {"fp-0,fp-1", true, "scan-1"}, counts: {"pass-0=1,pass-1=unknown", true, ""},
		}},
		{"scanners of an older pass", `UPDATE security_full_passes SET scanners_json = '{}' WHERE id = 'pass-0'`, "pass-0", map[string]answer{
			passes: {"pass-1", true, ""}, current: {"pass-1", false, ""}, latest: {"pass-1", false, ""},
			totals: {"1", false, ""}, found: {"fp-0,fp-1", true, ""}, counts: {"pass-1=1", true, ""},
		}},
		{"scanners of the newest pass", `UPDATE security_full_passes SET scanners_json = '{}' WHERE id = 'pass-1'`, "pass-1", map[string]answer{
			passes: {"pass-0", true, ""}, current: {"pass-0", true, ""}, latest: {"", true, ""},
			totals: {"", true, ""}, found: {"fp-0,fp-1", true, ""}, counts: {"pass-0=1", true, ""},
		}},
		{"start of the newest pass", `UPDATE security_full_passes SET started_at = 'yesterday' WHERE id = 'pass-1'`, "pass-1", map[string]answer{
			passes: {"pass-0", true, ""}, current: {"pass-0", true, ""}, latest: {"", true, ""},
			totals: {"", true, ""}, found: {"fp-0,fp-1", true, ""}, counts: {"pass-0=1", true, ""},
		}},
		{"roots of an older pass", `UPDATE security_full_passes SET required_roots_json = json_remove(required_roots_json, '$[0].scanners') WHERE id = 'pass-0'`, "pass-0", map[string]answer{
			passes: {"pass-1", true, ""}, current: {"pass-1", false, ""}, latest: {"pass-1", false, ""},
			totals: {"1", false, ""}, found: {"fp-0,fp-1", true, ""}, counts: {"pass-1=1", true, ""},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn, scope := upgradedPassDB(t, earlierPass)
			store := scanbase.NewSQLStore(conn)
			for _, id := range []string{"pass-0", "pass-1"} {
				testutil.FailErr(t, "complete pass", store.FullPasses.RecordPassRootProof(t.Context(), scanbase.PassRootProof{
					PassID: id, RootID: scope.RootID, Incarnation: scope.RootIncarnation, Audience: scanbase.PassCompletionAudience, Complete: true,
				}))
			}
			_, err := conn.ExecContext(t.Context(), tc.damage)
			testutil.FailErr(t, "damage pass", err)
			prov := &scanrecords.Provider{Coordinator: scanbase.NewCoordinator(store, nil, nil), Passes: store.FullPasses}
			readers := &recordrelations.Readers{}
			prov.BindRoot(readers, scope, "session")
			prov.BindSession(readers, sessionScope(scanrecords.SessionSummaryScope{ProjectID: scope.ProjectID, SessionID: "session", Authorized: true, Folders: []scanfindings.InventoryScope{{RootPath: releasedFolder}}}))
			for _, query := range queries {
				out, res, err := recordtest.Query(t.Context(), readers, query == counts, query)
				testutil.FailErr(t, query, err)
				want := tc.want[query]
				if got := strings.TrimSpace(out); got != want.rows {
					t.Errorf("%s = %q, want %q", query, got, want.rows)
				}
				gap := recordrelations.CoverageEntry{Reason: recordrelations.ReasonUnreadable, Subject: cmp.Or(want.scan, tc.pass), Count: 1}
				var got []recordrelations.CoverageEntry
				for _, entry := range res.Coverage {
					entry.Relation = ""
					got = append(got, entry)
				}
				if want.gap && !slices.Equal(got, []recordrelations.CoverageEntry{gap}) || !want.gap && len(got) != 0 {
					t.Errorf("%s lacks %+v, want a gap for %s: %v", query, got, gap.Subject, want.gap)
				}
			}
		})
	}
}

// The newest pass does not say for which project it scanned the folder, so its
// scans stay in view and every answer names it as unreadable. Another folder's
// damaged pass is not mentioned.
func TestPassWithUnreadableRootsStaysWithItsFolder(t *testing.T) {
	const latest = "SELECT count(DISTINCT pass_id) FROM scan_status WHERE latest_attempt = 1"
	for _, tc := range []struct{ name, roots string }{
		{"not a list", `{"not":"an-array"}`},
		{"a list of no roots", `[1]`},
		{"an empty list", `[ ]`},
		{"no project", `[{}]`},
		{"an empty project", `[{"root_id":"r","incarnation":"i","project_id":"","scanners":["opengrep"]}]`},
		{"a project that is no name", `[{"root_id":"r","incarnation":"i","project_id":7,"scanners":["opengrep"]}]`},
		{"no root id", `[{"root_id":" ","incarnation":"i","project_id":"PROJECT","scanners":["opengrep"]}]`},
		{"an incarnation that is no text", `[{"root_id":"r","incarnation":7,"project_id":"PROJECT","scanners":["opengrep"]}]`},
		{"no scanners", `[{"root_id":"r","incarnation":"i","project_id":"PROJECT"}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, scope := upgradedPassStore(t, earlierPass)
			roots := strings.ReplaceAll(tc.roots, "PROJECT", scope.ProjectID)
			_, err := store.DB().ExecContext(t.Context(), `UPDATE security_full_passes SET required_roots_json = ? WHERE id = 'pass-1'`, roots)
			testutil.FailErr(t, "damage roots", err)
			_, err = store.DB().ExecContext(t.Context(), `
				INSERT INTO security_full_passes (id, canonical_path, scanners_json, trigger, requested_at, started_at, required_roots_json)
				VALUES ('pass-elsewhere', '/repo/elsewhere', '["opengrep"]', 'manual', '2026-10-22T00:00:00Z', '2026-10-22T00:00:01Z', ?)`, roots)
			testutil.FailErr(t, "damage another folder's pass", err)
			prov := &scanrecords.Provider{Coordinator: scanbase.NewCoordinator(store, nil, nil), Passes: store.FullPasses}
			readers := &recordrelations.Readers{}
			prov.BindRoot(readers, scope, "session")
			prov.BindSession(readers, sessionScope(scanrecords.SessionSummaryScope{ProjectID: scope.ProjectID, SessionID: "session", Authorized: true, Folders: []scanfindings.InventoryScope{{RootPath: releasedFolder}}}))
			for _, read := range []struct {
				query, rows string
				session     bool
			}{
				{query: "SELECT pass_id FROM scan_passes", rows: "pass-0"},
				{query: "SELECT pass_id FROM scan_latest_attempt"},
				{query: "SELECT group_concat(scan_id) FROM (SELECT scan_id FROM scan_runs ORDER BY 1)", rows: "scan-0,scan-1"},
				{query: "SELECT group_concat(fingerprint) FROM (SELECT fingerprint FROM scan_findings ORDER BY 1)", rows: "fp-0,fp-1"},
				{query: releasedStatusQuery, rows: "1", session: true},
				{query: latest, rows: "0", session: true},
			} {
				out, res, err := recordtest.Query(t.Context(), readers, read.session, read.query)
				testutil.FailErr(t, read.query, err)
				if got := strings.TrimSpace(out); got != read.rows {
					t.Errorf("%s = %q, want %q", read.query, got, read.rows)
				}
				if len(res.Coverage) != 1 || res.Coverage[0].Reason != recordrelations.ReasonUnreadable || res.Coverage[0].Subject != "pass-1" || res.Coverage[0].Count != 1 {
					t.Errorf("%s lacks %+v, want only the unreadable pass", read.query, res.Coverage)
				}
			}
		})
	}
}
