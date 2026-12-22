package sourcerelations_test

import (
	"context"
	"errors"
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
	sqlDB, err := db.Open(dbPath)
	testutil.FailErr(t, "open db", err)
	t.Cleanup(func() { _ = sqlDB.Close() })

	now := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)
	_, err = sqlDB.ExecContext(ctx, `INSERT INTO projects (id, name, last_opened_at, created_at) VALUES (?, ?, ?, ?)`,
		"p1", "demo", now.Format(time.RFC3339), now.Format(time.RFC3339))
	testutil.FailErr(t, "seed project", err)

	store := sourceledger.New(sqlDB, filepath.Join(t.TempDir(), "blobs"), sourceledger.Timing{})
	rootDir := t.TempDir()
	outputDir := t.TempDir()
	_, err = sqlDB.ExecContext(ctx, `INSERT INTO project_roots (id, project_id, path, label, is_primary, added_at) VALUES (?, ?, ?, ?, ?, ?)`,
		"r1", "p1", rootDir, "app", 1, now.Format(time.RFC3339))
	testutil.FailErr(t, "seed root", err)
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
				Authorship: store,
			},
		},
	}
	return store, outputDir, tctx
}

type staticReachEval struct {
	reach recordrelations.Reach
}

func (s staticReachEval) RecordsReach(_ context.Context, _, _ string, _, _ map[recordrelations.Kind]bool, top recordrelations.Topology) (recordrelations.Reach, bool) {
	out := s.reach
	out.Topology = top
	return out, true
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
	if _, err := os.Stat(filepath.Join(outputDir, "versions")); !os.IsNotExist(err) {
		t.Fatalf("query created version file unexpectedly: %v", err)
	}

	// 2. Materializing by version_id writes a confined regular read-only file with exact ledger bytes.
	ref, ok := sourcerelations.ParseVersionPath((*changes[1].VersionPath)[len("@output/"):])
	if !ok {
		t.Fatalf("failed to parse version path %q", *changes[1].VersionPath)
	}
	relPath := "versions/" + ref.Version + "/" + ref.Label + "/" + ref.RelPath
	absPath, meta, err := sourcerelations.MaterializeVersionFile(ctx, tctx, nil, outputDir, relPath)
	testutil.FailErr(t, "materialize version_id", err)
	gotBytes, err := os.ReadFile(absPath)
	testutil.FailErr(t, "read materialized file", err)
	if string(gotBytes) != "package srv\n\nfunc Run() { println(\"ok\") }\n" {
		t.Fatalf("unexpected materialized content: %q", string(gotBytes))
	}
	info, err := os.Lstat(absPath)
	testutil.FailErr(t, "lstat materialized file", err)
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o222 != 0 {
		t.Fatalf("expected confined regular read-only file, got mode %v", info.Mode())
	}
	if meta.VersionID != *changes[1].VersionId {
		t.Fatalf("unexpected version meta: %+v", meta)
	}

	// 3. Cached-file contract: same-digest WRITABLE file must be replaced with read-only 0444.
	testutil.FailErr(t, "make cached file writable", os.Chmod(absPath, 0o644))
	absPath2, _, err := sourcerelations.MaterializeVersionFile(ctx, tctx, nil, outputDir, relPath)
	testutil.FailErr(t, "rematerialize over writable", err)
	info2, err := os.Lstat(absPath2)
	testutil.FailErr(t, "lstat after writable replace", err)
	if !info2.Mode().IsRegular() || info2.Mode().Perm()&0o222 != 0 {
		t.Fatalf("writable cached file was not replaced with read-only regular file: mode %v", info2.Mode())
	}

	// 4. Cached-file contract: symlink pointing to same-digest bytes must be rejected and replaced with regular 0444 file.
	decoy := filepath.Join(t.TempDir(), "decoy.go")
	testutil.FailErr(t, "write decoy", os.WriteFile(decoy, gotBytes, 0o444))
	testutil.FailErr(t, "chmod for remove", os.Chmod(absPath, 0o600))
	testutil.FailErr(t, "remove original", os.Remove(absPath))
	testutil.FailErr(t, "plant symlink", os.Symlink(decoy, absPath))
	absPath3, _, err := sourcerelations.MaterializeVersionFile(ctx, tctx, nil, outputDir, relPath)
	testutil.FailErr(t, "rematerialize over symlink", err)
	info3, err := os.Lstat(absPath3)
	testutil.FailErr(t, "lstat after symlink replace", err)
	if !info3.Mode().IsRegular() || info3.Mode()&os.ModeSymlink != 0 || info3.Mode().Perm()&0o222 != 0 {
		t.Fatalf("symlink cached entry was not replaced with regular read-only file: mode %v", info3.Mode())
	}

	// 5. Changed visibility after a successful read must refuse the cached file.
	withheld := &recordrelations.Reach{Kinds: map[recordrelations.Kind]bool{recordrelations.SessionKind: true}}
	_, _, err = sourcerelations.MaterializeVersionFile(ctx, tctx, withheld, outputDir, relPath)
	var tr *toolrejection.ToolReject
	if !errors.As(err, &tr) || tr.Code != "COMMAND_RECORDS_NOT_AVAILABLE" {
		t.Fatalf("expected COMMAND_RECORDS_NOT_AVAILABLE after visibility revocation, got %v", err)
	}

	// 6. Hidden root produces no file and os.ErrNotExist (no leak).
	_, _, err = sourcerelations.MaterializeVersionFile(ctx, tctx, nil, outputDir, "versions/head/secret-root/src/server.go")
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected os.ErrNotExist for hidden root, got %v", err)
	}

	// 7. Unretained version returns VersionNotRetainedError -> READ_PATH_NOT_FOUND with version_not_retained.
	_, _, err = sourcerelations.MaterializeVersionFile(ctx, tctx, nil, outputDir, "versions/nonexistent-ver/app/src/server.go")
	vnr, ok := sourcerelations.IsVersionNotRetained(err)
	if !ok {
		t.Fatalf("expected VersionNotRetainedError, got %v", err)
	}
	rej := vnr.ToolReject("read")
	if rej.Code != "READ_PATH_NOT_FOUND" || rej.Data["version_not_retained"] != true {
		t.Fatalf("unexpected ToolReject: %+v", rej)
	}

	// 8. source_lines and source_diff return attributed rows.
	lines, err := readers.SourceLines(ctx, recordrelations.Request{Equal: map[string]any{"path": "src/server.go"}})
	testutil.FailErr(t, "read source_lines", err)
	if len(lines) == 0 {
		t.Fatalf("expected non-empty source_lines")
	}
	diffRows, err := readers.SourceDiff(ctx, recordrelations.Request{Equal: map[string]any{
		"path":            "src/server.go",
		"base_version_id": *changes[0].VersionId,
		"head_version_id": *changes[1].VersionId,
	}})
	testutil.FailErr(t, "read source_diff", err)
	if len(diffRows) == 0 {
		t.Fatalf("expected non-empty source_diff rows")
	}
}

func TestVersionFilesBranchIsolationAndExternalSubsetStaging(t *testing.T) {
	store, outputDir, trunkTC := newLedgerFixture(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)

	branchA, err := sourcebranch.FromKindAndJob(api.SourceWorkspaceKindWorker, "jobA")
	testutil.FailErr(t, "branchA", err)
	branchB, err := sourcebranch.FromKindAndJob(api.SourceWorkspaceKindWorker, "jobB")
	testutil.FailErr(t, "branchB", err)

	// Identical path src/shared.go on trunk, worker-a, and worker-b.
	testutil.FailErr(t, "trunk create", store.Record(ctx, sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: "r1", Path: "src/shared.go", EntryKind: sourceledger.EntryKindFile},
		ProjectID:      "p1", BranchID: sourcebranch.Trunk, Op: api.SourceChangeOpCreate,
		Origin: api.SourceChangeOriginUser, After: []byte("trunk\n"), TS: now,
	}))
	testutil.FailErr(t, "worker-a edit", store.Record(ctx, sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: "r1", Path: "src/shared.go", EntryKind: sourceledger.EntryKindFile},
		ProjectID:      "p1", BranchID: branchA, Op: api.SourceChangeOpWrite,
		Origin: api.SourceChangeOriginAgent, SessionID: "sA", JobID: "jobA",
		Before: []byte("trunk\n"), After: []byte("worker-a\n"), TS: now.Add(time.Second),
	}))
	testutil.FailErr(t, "worker-b edit", store.Record(ctx, sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: "r1", Path: "src/shared.go", EntryKind: sourceledger.EntryKindFile},
		ProjectID:      "p1", BranchID: branchB, Op: api.SourceChangeOpWrite,
		Origin: api.SourceChangeOriginAgent, SessionID: "sB", JobID: "jobB",
		Before: []byte("trunk\n"), After: []byte("worker-b\n"), TS: now.Add(2 * time.Second),
	}))

	trunkHead, err := store.History.ResolveHead(ctx, "p1", sourcebranch.Trunk, "r1", "src/shared.go")
	testutil.FailErr(t, "trunk head", err)
	aHead, err := store.History.ResolveHead(ctx, "p1", branchA, "r1", "src/shared.go")
	testutil.FailErr(t, "branchA head", err)
	bHead, err := store.History.ResolveHead(ctx, "p1", branchB, "r1", "src/shared.go")
	testutil.FailErr(t, "branchB head", err)

	// Trunk reader cannot materialize worker-a's private version.
	_, _, err = sourcerelations.MaterializeVersionFile(ctx, trunkTC, nil, outputDir, "versions/"+aHead.VersionID+"/app/src/shared.go")
	if _, ok := sourcerelations.IsVersionNotRetained(err); !ok {
		t.Fatalf("expected trunk reader to be denied worker-a version, got %v", err)
	}

	// Worker-a reader can read its own branch version AND shared trunk ancestry,
	// but NEVER worker-b's version.
	workerATC := trunkTC
	workerATC.Identity.WorkerJobID = "jobA"
	workerATC.Source.SourceWorkspaceKind = api.SourceWorkspaceKindWorker
	workerATC.Source.WorkerBranchRoot = "/tmp/worker-a"

	if _, _, err := sourcerelations.MaterializeVersionFile(ctx, workerATC, nil, outputDir, "versions/"+aHead.VersionID+"/app/src/shared.go"); err != nil {
		t.Fatalf("worker-a own version failed: %v", err)
	}
	if _, _, err := sourcerelations.MaterializeVersionFile(ctx, workerATC, nil, outputDir, "versions/"+trunkHead.VersionID+"/app/src/shared.go"); err != nil {
		t.Fatalf("worker-a shared trunk ancestry failed: %v", err)
	}
	if _, _, err := sourcerelations.MaterializeVersionFile(ctx, workerATC, nil, outputDir, "versions/"+bHead.VersionID+"/app/src/shared.go"); err == nil {
		t.Fatalf("worker-a unexpectedly read worker-b version")
	}

	// Installed-program staging: launch 1 stages two versions, launch 2 stages only a subset.
	allowAll := staticReachEval{reach: recordrelations.Reach{Kinds: map[recordrelations.Kind]bool{recordrelations.RootKind: true}}}
	denyRoot := staticReachEval{reach: recordrelations.Reach{Kinds: map[recordrelations.Kind]bool{recordrelations.SessionKind: true}}}

	// Withheld root kind refuses installed launch before staging.
	_, _, err = sourcerelations.StageExternalVersionArgs(ctx, denyRoot, trunkTC, []string{"diff", "@output/versions/" + trunkHead.VersionID + "/app/src/shared.go"})
	var tr *toolrejection.ToolReject
	if !errors.As(err, &tr) || tr.Code != "COMMAND_RECORDS_NOT_AVAILABLE" {
		t.Fatalf("expected COMMAND_RECORDS_NOT_AVAILABLE on withheld external launch, got %v", err)
	}

	// Launch 1 with head + explicit trunk version.
	argv1, cleanup1, err := sourcerelations.StageExternalVersionArgs(ctx, allowAll, trunkTC, []string{
		"diff",
		"@output/versions/head/app/src/shared.go",
		"@output/versions/" + trunkHead.VersionID + "/app/src/shared.go",
	})
	testutil.FailErr(t, "stage launch 1", err)
	if _, err := os.Stat(argv1[1]); err != nil {
		t.Fatalf("launch 1 arg 1 missing: %v", err)
	}
	if _, err := os.Stat(argv1[2]); err != nil {
		t.Fatalf("launch 1 arg 2 missing: %v", err)
	}
	cleanup1()
	if _, err := os.Stat(argv1[1]); !os.IsNotExist(err) {
		t.Fatalf("launch 1 staged file survived cleanup: %v", err)
	}

	// Launch 2 names only head; the earlier explicit version path is absent from launch 2's staging dir.
	argv2, cleanup2, err := sourcerelations.StageExternalVersionArgs(ctx, allowAll, trunkTC, []string{
		"cat",
		"@output/versions/head/app/src/shared.go",
	})
	testutil.FailErr(t, "stage launch 2", err)
	defer cleanup2()
	if _, err := os.Stat(argv2[1]); err != nil {
		t.Fatalf("launch 2 arg 1 missing: %v", err)
	}
	unrequestedInLaunch2 := filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(argv2[1])))), trunkHead.VersionID, "app", "src", "shared.go")
	if _, err := os.Stat(unrequestedInLaunch2); !os.IsNotExist(err) {
		t.Fatalf("launch 2 exposed unrequested version file: %v", err)
	}
}
