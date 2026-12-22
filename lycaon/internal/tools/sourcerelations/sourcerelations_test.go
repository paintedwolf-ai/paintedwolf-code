package sourcerelations_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/sourcerelations"
	"github.com/lycaon/lycaon/pkg/api"
)

func newLedgerFixture(t *testing.T) (*sourceledger.Store, string, tools.ToolContext) {
	t.Helper()
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "app.db")
	sqlDB, err := db.Open(ctx, dbPath)
	testutil.FailErr(t, "open db", err)
	t.Cleanup(func() { _ = sqlDB.Close() })

	now := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)
	_, err = sqlDB.ExecContext(ctx, `INSERT INTO projects (id, name, last_opened_at, created_at) VALUES (?, ?, ?, ?)`,
		"p1", "demo", now.Format(time.RFC3339), now.Format(time.RFC3339))
	testutil.FailErr(t, "seed project", err)

	store := sourceledger.New(sqlDB, filepath.Join(t.TempDir(), "blobs"), sourceledger.Timing{})
	rootDir := t.TempDir()
	outputDir := t.TempDir()
	root := projectroot.RootRef{ID: "r1", Label: "app", Path: rootDir, IsPrimary: true}

	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: "p1", SessionID: "s1"},
		Host:     tools.InvocationHost{SessionOutputDir: outputDir},
		Source: tools.InvocationSource{
			Roots:        []projectroot.RootRef{root},
			ActiveRootID: "r1",
			History: tools.SourceHistory{
				Files:      store.History,
				Comparison: store.Comparisons,
				Git:        store.Git,
				Authorship: store.History,
			},
		},
	}
	return store, outputDir, tctx
}

func TestSourceRelationsAndVersionFileMaterialization(t *testing.T) {
	store, outputDir, tctx := newLedgerFixture(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)

	testutil.FailErr(t, "create", store.Record(ctx, sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: "r1", Path: "src/server.go", EntryKind: sourceledger.EntryKindFile},
		ProjectID:      "p1", Op: api.SourceChangeOpCreate, Origin: api.SourceChangeOriginUser,
		After: []byte("package srv\n\nfunc Run() {}\n"), TS: now,
	}))
	testutil.FailErr(t, "edit", store.Record(ctx, sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: "r1", Path: "src/server.go", EntryKind: sourceledger.EntryKindFile},
		ProjectID:      "p1", Op: api.SourceChangeOpWrite, Origin: api.SourceChangeOriginAgent,
		SessionID: "s1", Turn: 1, ToolName: "edit",
		Before: []byte("package srv\n\nfunc Run() {}\n"),
		After:  []byte("package srv\n\nfunc Run() { println(\"ok\") }\n"),
		TS:     now.Add(time.Second),
	}))

	readers := &recordrelations.Readers{}
	sourcerelations.BindRoot(readers, sourcerelations.RootConfig{
		ProjectID: "p1",
		SessionID: "s1",
		Root:      tctx.Source.Roots[0],
		AllRoots:  tctx.Source.Roots,
		Branch:    sourcebranch.Trunk,
		History:   tctx.Source.History,
	})

	// 1. source_changes returns both changes in seq order with version_path, without creating any file.
	changes, err := readers.SourceChanges(ctx, recordrelations.Request{Equal: map[string]any{"path": "src/server.go"}})
	testutil.FailErr(t, "read source_changes", err)
	if len(changes) != 2 {
		t.Fatalf("expected 2 source_changes rows, got %d", len(changes))
	}
	if changes[0].Actor != "user" || changes[1].Actor != "you" {
		t.Fatalf("unexpected actors: %q, %q", changes[0].Actor, changes[1].Actor)
	}
	if changes[1].VersionPath == nil || changes[1].ParentVersionPath == nil {
		t.Fatalf("expected non-NULL version paths for retained versions, got %+v", changes[1])
	}
	// Query must never create a file under @output/versions/.
	if _, err := os.Stat(filepath.Join(outputDir, "versions")); !os.IsNotExist(err) {
		t.Fatalf("query created version file unexpectedly: %v", err)
	}

	// 2. Materializing by version_id and head writes a read-only file with exact ledger bytes.
	ref, ok := sourcerelations.ParseVersionPath((*changes[1].VersionPath)[len("@output/"):])
	if !ok {
		t.Fatalf("failed to parse version path %q", *changes[1].VersionPath)
	}
	absPath, meta, err := sourcerelations.MaterializeVersionFile(ctx, tctx, nil, outputDir, "versions/"+ref.Version+"/"+ref.Label+"/"+ref.RelPath)
	testutil.FailErr(t, "materialize version_id", err)
	gotBytes, err := os.ReadFile(absPath)
	testutil.FailErr(t, "read materialized file", err)
	if string(gotBytes) != "package srv\n\nfunc Run() { println(\"ok\") }\n" {
		t.Fatalf("unexpected materialized content: %q", string(gotBytes))
	}
	info, err := os.Stat(absPath)
	testutil.FailErr(t, "stat materialized file", err)
	if info.Mode().Perm()&0o222 != 0 {
		t.Fatalf("expected read-only version file, got mode %o", info.Mode().Perm())
	}
	if meta.VersionID != *changes[1].VersionID {
		t.Fatalf("unexpected version meta: %+v", meta)
	}

	// 3. Hidden root produces no file and os.ErrNotExist (no leak).
	_, _, err = sourcerelations.MaterializeVersionFile(ctx, tctx, nil, outputDir, "versions/head/secret-root/src/server.go")
	if !os.IsNotExist(err) {
		t.Fatalf("expected os.ErrNotExist for hidden root, got %v", err)
	}

	// 4. Unretained version returns VersionNotRetainedError -> READ_PATH_NOT_FOUND with version_not_retained.
	_, _, err = sourcerelations.MaterializeVersionFile(ctx, tctx, nil, outputDir, "versions/nonexistent-ver/app/src/server.go")
	vnr, ok := sourcerelations.IsVersionNotRetained(err)
	if !ok {
		t.Fatalf("expected VersionNotRetainedError, got %v", err)
	}
	rej := vnr.ToolReject("read")
	if rej.Code != "READ_PATH_NOT_FOUND" || rej.Data["version_not_retained"] != true {
		t.Fatalf("unexpected ToolReject: %+v", rej)
	}

	// 5. Withheld root kind returns COMMAND_RECORDS_NOT_AVAILABLE.
	withheld := &recordrelations.Reach{Kinds: map[recordrelations.Kind]bool{recordrelations.KindSession: true}}
	_, _, err = sourcerelations.MaterializeVersionFile(ctx, tctx, withheld, outputDir, "versions/head/app/src/server.go")
	var tr *toolrejection.ToolReject
	if err == nil || !errorsAs(err, &tr) || tr.Code != "COMMAND_RECORDS_NOT_AVAILABLE" {
		t.Fatalf("expected COMMAND_RECORDS_NOT_AVAILABLE for withheld root kind, got %v", err)
	}

	// 6. source_lines and source_diff return attributed rows.
	lines, err := readers.SourceLines(ctx, recordrelations.Request{Equal: map[string]any{"path": "src/server.go"}})
	testutil.FailErr(t, "read source_lines", err)
	if len(lines) == 0 {
		t.Fatalf("expected non-empty source_lines")
	}
	diffRows, err := readers.SourceDiff(ctx, recordrelations.Request{Equal: map[string]any{
		"path":            "src/server.go",
		"base_version_id": *changes[0].VersionID,
		"head_version_id": *changes[1].VersionID,
	}})
	testutil.FailErr(t, "read source_diff", err)
	if len(diffRows) == 0 {
		t.Fatalf("expected non-empty source_diff rows")
	}
}

func errorsAs(err error, target **toolrejection.ToolReject) bool {
	if tr, ok := err.(*toolrejection.ToolReject); ok {
		*target = tr
		return true
	}
	return false
}
