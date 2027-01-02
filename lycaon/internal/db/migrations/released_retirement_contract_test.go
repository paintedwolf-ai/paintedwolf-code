package migrations_test

import (
	"database/sql"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/db/migrations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/releasedstore"
)

const retirementCorpus = "../../../testdata/upgrade-corpus"

// shippedRawDrops are the drops released steps made before DropReleased
// existed. Their sources are checksummed and cannot change.
var shippedRawDrops = map[string]map[string]string{
	"presence_authenticators.sql": {
		"managed_secret_reveals": "rebuilt under the same name with a widened CHECK; every row is copied first",
		"vault_unlocks":          "rebuilt under the same name with a widened CHECK; every row is copied first",
	},
	"sourcemanifest/layout.sql": {
		"source_manifest_staging": "rebuilt under the same name for the per-root manifest layout; staging rows are ephemeral build scratch",
	},
	"source_namespace_projection.sql": {
		"rewind_operations.journal_path": "journals resolve from operation identity in the current installation's checkpoint tree",
	},
	"source_namespace.go": {
		"source_checkpoint_entries": "write-only delta; checkpoints resolve through created_ordinal and the effect ledger",
	},
	"vault_unlock_away.sql": {
		"vault_unlocks": "rebuilt under the same name with a widened end_reason CHECK; every row is copied first",
	},
	"path_grant_record.sql": {
		"chat_grants": "rebuilt under the same name with a kind CHECK constraint; every row is rewritten and copied first",
	},
	"local_port_grant.sql": {
		"chat_grants": "rebuilt under the same name with a kind CHECK constraint dropping retired port kinds; every row is rewritten and copied first",
	},
	"authority_kinds.go": {
		"chat_grants": "rebuilt under the same name with a kind CHECK constraint allowing only grant and ask_quiet; every row is rewritten and copied first",
	},
	"capability_grant_store.sql": {
		"chat_grants": "rebuilt under the same name with a kind CHECK constraint dropping socket_chat and direct_ip_chat; every row is rewritten and copied first",
	},
}

var (
	dropTable  = regexp.MustCompile(`(?i)\bDROP\s+TABLE\s+(?:IF\s+EXISTS\s+)?"?(\w+)"?`)
	dropColumn = regexp.MustCompile(`(?i)\bALTER\s+TABLE\s+"?(\w+)"?\s+DROP\s+(?:COLUMN\s+)?"?(\w+)"?`)
)

// releasedNames lists every table and table.column in a released corpus store.
func releasedNames(t *testing.T) map[string]bool {
	t.Helper()
	names := map[string]bool{}
	for _, path := range retirementCorpusStores(t) {
		database := openCorpusCopy(t, path)
		for table, columns := range corpusColumns(t, database) {
			names[table] = true
			for _, column := range columns {
				names[table+"."+column] = true
			}
		}
		testutil.FailErr(t, "close corpus store", database.Close())
	}
	return names
}

func retirementCorpusStores(t *testing.T) []string {
	t.Helper()
	stores, err := filepath.Glob(filepath.Join(retirementCorpus, "*", "store.db"))
	testutil.FailErr(t, "list corpus stores", err)
	if len(stores) == 0 {
		t.Fatal("upgrade corpus has no stores")
	}
	return stores
}

func openCorpusCopy(t *testing.T, path string) *sql.DB {
	t.Helper()
	raw, err := os.ReadFile(path)
	testutil.FailErr(t, "read corpus store", err)
	copied := filepath.Join(t.TempDir(), "store.db")
	testutil.FailErr(t, "copy corpus store", os.WriteFile(copied, raw, 0o600))
	database, err := sql.Open("sqlite", copied)
	testutil.FailErr(t, "open corpus store", err)
	return database
}

func corpusColumns(t *testing.T, database *sql.DB) map[string][]string {
	t.Helper()
	rows, err := database.QueryContext(t.Context(), `SELECT m.name, p.name FROM sqlite_schema m JOIN pragma_table_info(m.name) p WHERE m.type = 'table' AND m.name NOT LIKE 'sqlite_%'`)
	testutil.FailErr(t, "read corpus columns", err)
	defer func() { _ = rows.Close() }()
	out := map[string][]string{}
	for rows.Next() {
		var table, column string
		testutil.FailErr(t, "scan corpus column", rows.Scan(&table, &column))
		out[table] = append(out[table], column)
	}
	testutil.FailErr(t, "finish corpus columns", rows.Err())
	return out
}

// A migration drops a released table or column only through DropReleased,
// apart from the shipped drops above.
func TestMigrationsDropReleasedNamesOnlyThroughTheHelper(t *testing.T) {
	released := releasedNames(t)
	var sources []string
	testutil.FailErr(t, "list migration sources", fs.WalkDir(os.DirFS("."), ".", func(source string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			sources = append(sources, source)
		}
		return err
	}))
	var checked []string
	for _, name := range sources {
		if name == "retire.go" || strings.HasSuffix(name, "_test.go") || (!strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, ".sql")) {
			continue
		}
		checked = append(checked, name)
		raw, err := os.ReadFile(name)
		testutil.FailErr(t, "read migration source", err)
		for _, target := range rawDropTargets(string(raw)) {
			if !released[target] {
				continue
			}
			if reason := shippedRawDrops[name][target]; reason == "" {
				t.Errorf("%s drops released %s directly; use migrations.DropReleased with a registered retirement", name, target)
			}
		}
	}
	if len(checked) == 0 {
		t.Fatal("no migration sources examined")
	}
}

func rawDropTargets(text string) []string {
	var dropped []string
	for _, match := range dropColumn.FindAllStringSubmatch(text, -1) {
		dropped = append(dropped, match[1]+"."+match[2])
	}
	for _, match := range dropTable.FindAllStringSubmatch(text, -1) {
		dropped = append(dropped, match[1])
	}
	return dropped
}

// Every registered retirement is reproduced from the released corpus: some
// fixture must hold the rows, and after the upgrade Rebuild returns exactly
// what Capture read before it.
func TestRegisteredRetirementsReproduceReleasedCorpusRows(t *testing.T) {
	testutil.SkipIfRace(t, "single-goroutine corpus replay; test:full runs it")
	for step, retirements := range migrations.RegisteredRetirements() {
		for _, r := range retirements {
			t.Run(step+"/"+r.Table+"/"+r.Column, func(t *testing.T) {
				if r.Discard != "" {
					requireDiscarded(t, r)
					return
				}
				populated := 0
				for _, path := range retirementCorpusStores(t) {
					database := openCorpusCopy(t, path)
					columns := corpusColumns(t, database)
					if _, ok := columns[r.Table]; !ok || (r.Column != "" && !slices.Contains(columns[r.Table], r.Column)) {
						testutil.FailErr(t, "close corpus store", database.Close())
						continue
					}
					if r.Table == "delegations" || r.Table == "delegation_legs" {
						releasedstore.SeedDelegations(t, database)
					}
					if r.Table == "source_worktrees" {
						releasedstore.SeedSourceWorktrees(t, database)
					}
					if r.Table == "worker_outcome_deliveries" {
						seedWorkerOutcomes(t, database)
					}
					if r.Table == "checkpoint_decision_stamps" {
						releasedstore.SeedCheckpointDecisionStamps(t, database)
					}
					var captured []string
					if r.Table == "session_progress" && r.Column == "content" {
						releasedstore.SeedSessionProgress(t, database)
						captured = retirementProgressRows(t, database, r.Capture)
					} else {
						captured = retirementRows(t, database, r.Capture)
					}
					var file string
					testutil.FailErr(t, "locate corpus copy", database.QueryRowContext(t.Context(), `SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&file))
					testutil.FailErr(t, "close corpus store", database.Close())
					if len(captured) == 0 {
						continue
					}
					populated++
					testutil.FailErr(t, "upgrade corpus store", db.UpgradeStaged(t.Context(), file))
					upgraded, err := db.OpenReadOnly(t.Context(), file)
					testutil.FailErr(t, "open upgraded store", err)
					if r.Table == "worker_outcome_deliveries" {
						checkWorkerOutcomes(t, upgraded)
					}
					rebuilt := retirementRows(t, upgraded, r.Rebuild)
					testutil.FailErr(t, "close upgraded store", upgraded.Close())
					if !slices.Equal(rebuilt, captured) {
						t.Errorf("%s: rebuild %v, released rows %v", path, rebuilt, captured)
					}
				}
				if populated == 0 {
					t.Fatalf("no released corpus fixture holds %s %s rows; seed them when preparing the release corpus", r.Table, r.Column)
				}
			})
		}
	}
}

// requireDiscarded checks that a discard declares no rows to reproduce and that
// every released store that had the table or column loses it on upgrade.
func requireDiscarded(t *testing.T, r migrations.Retirement) {
	t.Helper()
	if r.Capture != "" || r.Rebuild != "" {
		t.Fatalf("discarded %s %s declares rows to reproduce", r.Table, r.Column)
	}
	upgraded := 0
	for _, path := range retirementCorpusStores(t) {
		database := openCorpusCopy(t, path)
		columns := corpusColumns(t, database)
		var file string
		testutil.FailErr(t, "locate corpus copy", database.QueryRowContext(t.Context(), `SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&file))
		testutil.FailErr(t, "close corpus store", database.Close())
		if _, ok := columns[r.Table]; !ok || (r.Column != "" && !slices.Contains(columns[r.Table], r.Column)) {
			continue
		}
		upgraded++
		testutil.FailErr(t, "upgrade corpus store", db.UpgradeStaged(t.Context(), file))
		after, err := db.OpenReadOnly(t.Context(), file)
		testutil.FailErr(t, "open upgraded store", err)
		remaining := corpusColumns(t, after)
		testutil.FailErr(t, "close upgraded store", after.Close())
		if _, ok := remaining[r.Table]; ok && (r.Column == "" || slices.Contains(remaining[r.Table], r.Column)) {
			t.Errorf("%s: upgrade kept discarded %s %s", path, r.Table, r.Column)
		}
	}
	if upgraded == 0 {
		t.Fatalf("no released corpus fixture has %s %s to discard", r.Table, r.Column)
	}
}

func retirementRows(t *testing.T, database *sql.DB, query string) []string {
	t.Helper()
	rows, err := database.QueryContext(t.Context(), query)
	testutil.FailErr(t, "read retirement rows", err)
	defer func() { _ = rows.Close() }()
	columns, err := rows.Columns()
	testutil.FailErr(t, "read retirement columns", err)
	var out []string
	for rows.Next() {
		values := make([]any, len(columns))
		targets := make([]any, len(columns))
		for i := range values {
			targets[i] = &values[i]
		}
		testutil.FailErr(t, "scan retirement row", rows.Scan(targets...))
		encoded, err := json.Marshal(values)
		testutil.FailErr(t, "encode retirement row", err)
		out = append(out, string(encoded))
	}
	testutil.FailErr(t, "finish retirement rows", rows.Err())
	slices.Sort(out)
	return out
}

func retirementProgressRows(t *testing.T, database *sql.DB, query string) []string {
	t.Helper()
	rows, err := database.QueryContext(t.Context(), query)
	testutil.FailErr(t, "read released progress documents", err)
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var sessionID, runID, content string
		testutil.FailErr(t, "scan document", rows.Scan(&sessionID, &runID, &content))
		for _, value := range migrations.ShippedProgressRows(sessionID, runID, content) {
			encoded, err := json.Marshal(value)
			testutil.FailErr(t, "encode progress row", err)
			out = append(out, string(encoded))
		}
	}
	testutil.FailErr(t, "finish progress documents", rows.Err())
	slices.Sort(out)
	return out
}

func TestShippedProgressPreservesUnicodeLabelBoundaries(t *testing.T) {
	got := migrations.ShippedProgressRows("chat", "run", "- [ ] \u00a0Check output\u0085\n\u0085- [x] Keep prefix\u00a0")
	var rows []string
	for _, row := range got {
		rows = append(rows, row[4].(string))
	}
	if want := []string{"Check output", "Keep prefix"}; !slices.Equal(rows, want) {
		t.Fatalf("captured labels = %q, want %q", rows, want)
	}

	// Freeze inline pair, uppercase X, and star-bullet expectations independently
	// of parser changes, and verify persistence through db.UpgradeStaged.
	inline := migrations.ShippedProgressRows("chat", "run", "* [X] One - [-] Two")
	if len(inline) != 2 {
		t.Fatalf("inline pair count = %d, want 2 (%+v)", len(inline), inline)
	}
	if inline[0][2] != int64(0) || inline[0][3] != "done" || inline[0][4] != "One" {
		t.Fatalf("first inline item = %+v, want ord=0 state=done label=One", inline[0])
	}
	if inline[1][2] != int64(1) || inline[1][3] != "na" || inline[1][4] != "Two" {
		t.Fatalf("second inline item = %+v, want ord=1 state=na label=Two", inline[1])
	}

	for _, path := range retirementCorpusStores(t) {
		database := openCorpusCopy(t, path)
		columns := corpusColumns(t, database)
		if !slices.Contains(columns["session_progress"], "content") {
			testutil.FailErr(t, "close corpus store", database.Close())
			continue
		}
		var sessionID string
		testutil.FailErr(t, "pick corpus session", database.QueryRowContext(t.Context(), `SELECT id FROM sessions ORDER BY id LIMIT 1`).Scan(&sessionID))
		_, err := database.ExecContext(t.Context(), `
			INSERT INTO session_progress (session_id, workflow_run_id, content, updated_at)
			VALUES (?, 'run-inline', '* [X] One - [-] Two', '2026-10-01T00:00:00Z')
			ON CONFLICT(session_id) DO UPDATE SET workflow_run_id = excluded.workflow_run_id, content = excluded.content, updated_at = excluded.updated_at
		`, sessionID)
		testutil.FailErr(t, "seed inline checklist progress", err)
		var file string
		testutil.FailErr(t, "locate corpus copy", database.QueryRowContext(t.Context(), `SELECT file FROM pragma_database_list WHERE name = 'main'`).Scan(&file))
		testutil.FailErr(t, "close corpus store", database.Close())

		testutil.FailErr(t, "upgrade inline checklist corpus", db.UpgradeStaged(t.Context(), file))
		upgraded, err := db.OpenReadOnly(t.Context(), file)
		testutil.FailErr(t, "open upgraded inline checklist store", err)
		var nextSeq int
		testutil.FailErr(t, "read next_item_seq", upgraded.QueryRowContext(t.Context(), `SELECT next_item_seq FROM session_progress WHERE session_id = ?`, sessionID).Scan(&nextSeq))
		if nextSeq != 3 {
			t.Fatalf("%s: next_item_seq = %d, want 3", path, nextSeq)
		}
		type item struct {
			id    string
			ord   int
			state string
			label string
		}
		readItems := func() []item {
			rows, err := upgraded.QueryContext(t.Context(), `SELECT item_id, ord, state, label FROM session_progress_items WHERE session_id = ? ORDER BY ord`, sessionID)
			testutil.FailErr(t, "read persisted checklist items", err)
			defer func() { _ = rows.Close() }()
			var items []item
			for rows.Next() {
				var it item
				testutil.FailErr(t, "scan checklist item", rows.Scan(&it.id, &it.ord, &it.state, &it.label))
				items = append(items, it)
			}
			testutil.FailErr(t, "finish checklist items", rows.Err())
			return items
		}
		persisted := readItems()
		testutil.FailErr(t, "close upgraded inline checklist store", upgraded.Close())
		wantPersisted := []item{
			{id: "p1", ord: 0, state: "done", label: "One"},
			{id: "p2", ord: 1, state: "na", label: "Two"},
		}
		if !slices.Equal(persisted, wantPersisted) {
			t.Fatalf("%s: persisted checklist items = %+v, want %+v", path, persisted, wantPersisted)
		}
		break
	}
}

func seedWorkerOutcomes(t *testing.T, database *sql.DB) {
	t.Helper()
	_, err := database.ExecContext(t.Context(), `
		INSERT INTO sessions (id, project_id, owner_person_id, posture, created_at, activity_at, updated_at)
		SELECT 'receipt-parent', project_id, owner_person_id, 'build', created_at, activity_at, updated_at FROM sessions LIMIT 1;
		INSERT INTO sessions (id, project_id, owner_person_id, posture, parent_session_id, created_at, activity_at, updated_at)
		SELECT 'receipt-child', project_id, owner_person_id, 'build', id, created_at, activity_at, updated_at FROM sessions WHERE id = 'receipt-parent';
		WITH jobs(id, status, child, result, error) AS (VALUES
			('receipt-read', 'complete', NULL, '{}', NULL),
			('receipt-open', 'complete', NULL, '{}', NULL),
			('receipt-answered', 'held', 'receipt-child', '{"status":"needs_decision"}', NULL),
			('receipt-failed', 'failed', NULL, NULL, 'interrupted'),
			('receipt-canceled', 'canceled', NULL, NULL, NULL))
		INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, result_json, error, created_at)
		SELECT j.id, s.project_id, s.id, j.child, 'researcher', j.status, 'prompt', 'brief', j.result, j.error, s.created_at
		FROM jobs j JOIN sessions s ON s.id = 'receipt-parent';
		INSERT INTO worker_results (id, worker_job_id, status, result_json, created_at)
		SELECT 'result-' || id, id, status, result_json, created_at FROM worker_jobs WHERE id IN ('receipt-read', 'receipt-open');
		INSERT INTO worker_decisions (child_session_id, job_id, decision_json, created_at)
		SELECT child_session_id, id, '{}', created_at FROM worker_jobs WHERE id = 'receipt-answered';
		INSERT INTO worker_outcome_deliveries (worker_job_id, delivered_at)
		SELECT id, created_at FROM worker_jobs WHERE id IN ('receipt-read', 'receipt-answered', 'receipt-failed');`)
	testutil.FailErr(t, "seed released outcomes", err)
}

func checkWorkerOutcomes(t *testing.T, database *sql.DB) {
	t.Helper()
	got := retirementRows(t, database, `
		SELECT worker_job_id, outcome_kind, delivered_at IS NOT NULL
		FROM worker_current_outcomes WHERE parent_session_id = 'receipt-parent' AND outcome_id <> ''`)
	want := []string{
		`["receipt-answered","decision",1]`,
		`["receipt-canceled","result",0]`,
		`["receipt-failed","result",1]`,
		`["receipt-open","result",0]`,
		`["receipt-read","result",1]`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("upgraded outcomes %v, want %v", got, want)
	}
}
