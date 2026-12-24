package sourcerelations_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/sourcerelations"
	"github.com/lycaon/lycaon/pkg/api"
)

func newLedgerFixture(t *testing.T) (*sourceledger.Store, db.Handle, string, tools.ToolContext) {
	t.Helper()
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "app.db")
	sqlDB := testdbfixture.OpenPath(t, dbPath)

	now := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)
	_, err := sqlDB.ExecContext(ctx, `INSERT INTO projects (id, name, last_opened_at, created_at) VALUES (?, ?, ?, ?)`,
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
			},
		},
	}
	return store, sqlDB, outputDir, tctx
}

func everyPath(context.Context) (func(string) bool, error) {
	return func(string) bool { return true }, nil
}

type staticBoundary struct {
	reach       recordrelations.Reach
	profileOK   bool
	rulesOK     bool
	denied      map[recordrelations.Kind]bool
	asked       map[recordrelations.Kind]bool
	deniedPaths map[string]bool
}

func (s staticBoundary) RecordsReach(_ context.Context, _, _ string, _ recordrelations.CommandScope, denied, asked map[recordrelations.Kind]bool, top recordrelations.Topology) (recordrelations.Reach, bool) {
	if !s.profileOK {
		return recordrelations.Reach{}, false
	}
	out := s.reach
	if out.Kinds != nil {
		copied := make(map[recordrelations.Kind]bool, len(out.Kinds))
		for k, v := range out.Kinds {
			copied[k] = v
		}
		for k, d := range denied {
			if d {
				delete(copied, k)
			}
		}
		out.Kinds = copied
	}
	if len(asked) > 0 {
		out.AskKinds = asked
	}
	out.Topology = top
	return out, true
}

// context binds the approval rules the boundary's caller reads.
func (s staticBoundary) context(tctx tools.ToolContext) tools.ToolContext {
	if s.rulesOK {
		tctx.Host.RecordsApprovalGate = kindGate{denied: s.denied, asked: s.asked}
	}
	return tctx
}

type kindGate struct {
	settings.BypassApprovalGate
	denied, asked map[recordrelations.Kind]bool
}

func (g kindGate) Evaluate(_ context.Context, action hitl.ProposedAction) (*hitl.ApprovalResult, error) {
	kind := recordrelations.Kind(action.Resources.ApprovalSubject)
	switch {
	case g.denied[kind]:
		return &hitl.ApprovalResult{Denied: true}, nil
	case g.asked[kind]:
		return &hitl.ApprovalResult{Decision: &gate.Decision{}}, nil
	}
	return &hitl.ApprovalResult{}, nil
}

func (s staticBoundary) AssertReadScope(_ context.Context, _, relPath, _ string) error {
	if s.deniedPaths[relPath] {
		return errors.New("path denied by read scope")
	}
	return nil
}

func positiveAuth(rootIDs ...string) sourcerelations.VersionAuthority {
	vis := make(map[string]bool, len(rootIDs))
	for _, id := range rootIDs {
		vis[id] = true
	}
	return sourcerelations.VersionAuthority{
		Reach: &recordrelations.Reach{
			Kinds:    recordrelations.AllKinds(),
			Topology: recordrelations.Topology{VisibleRoots: vis},
		},
		AssertReadScope: func(context.Context, string, string, string) error { return nil },
	}
}

func TestSourceRelationsAndVersionFileMaterialization(t *testing.T) {
	store, _, outputDir, tctx := newLedgerFixture(t)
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
		Readable:  everyPath,
	})

	// 1. source_changes returns both changes in seq order with version_path, without creating any file.
	changes, gaps, err := readers.SourceChanges(ctx, recordrelations.Request{Equal: map[string]any{"path": "src/server.go"}})
	testutil.FailErr(t, "read source_changes", err)
	if len(gaps) != 0 {
		t.Fatalf("settled history reported gaps: %+v", gaps)
	}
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

	// 2. Materializing by version_id with positive authority writes a confined regular read-only file.
	ref, ok := sourcerelations.ParseVersionPath((*changes[1].VersionPath)[len("@output/"):])
	if !ok {
		t.Fatalf("failed to parse version path %q", *changes[1].VersionPath)
	}
	relPath := "versions/" + ref.Version + "/" + ref.Label + "/" + ref.RelPath
	auth := positiveAuth("r1")
	absPath, meta, err := sourcerelations.MaterializeVersionFile(ctx, tctx, auth, outputDir, relPath)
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
	absPath2, _, err := sourcerelations.MaterializeVersionFile(ctx, tctx, auth, outputDir, relPath)
	testutil.FailErr(t, "rematerialize over writable", err)
	info2, err := os.Lstat(absPath2)
	testutil.FailErr(t, "lstat after writable replace", err)
	if !info2.Mode().IsRegular() || info2.Mode().Perm()&0o222 != 0 {
		t.Fatalf("writable cached file was not replaced with read-only regular file: mode %v", info2.Mode())
	}

	// 4. Cached-file contract: symlink pointing to same-digest bytes must be rejected and replaced with regular 0444 file.
	decoy := filepath.Join(t.TempDir(), "decoy.go")
	testutil.FailErr(t, "write decoy", os.WriteFile(decoy, gotBytes, 0o444))
	testutil.FailErr(t, "remove original", os.Remove(absPath))
	testutil.FailErr(t, "plant symlink", os.Symlink(decoy, absPath))
	absPath3, _, err := sourcerelations.MaterializeVersionFile(ctx, tctx, auth, outputDir, relPath)
	testutil.FailErr(t, "rematerialize over symlink", err)
	info3, err := os.Lstat(absPath3)
	testutil.FailErr(t, "lstat after symlink replace", err)
	if !info3.Mode().IsRegular() || info3.Mode()&os.ModeSymlink != 0 || info3.Mode().Perm()&0o222 != 0 {
		t.Fatalf("symlink cached entry was not replaced with regular read-only file: mode %v", info3.Mode())
	}

	// 5. Fail-closed positive SD04 authority even AFTER prior successful materialization:
	//    (a) missing evaluator / nil Reach -> COMMAND_RECORDS_NOT_AVAILABLE
	var tr *toolrejection.ToolReject
	_, _, err = sourcerelations.MaterializeVersionFile(ctx, tctx, sourcerelations.ResolveVersionAuthority(ctx, nil, tctx), outputDir, relPath)
	if !errors.As(err, &tr) || tr.Code != policycode.CommandRecordsNotAvailable {
		t.Fatalf("expected fail-closed COMMAND_RECORDS_NOT_AVAILABLE for nil evaluator, got %v", err)
	}
	//    (b) missing/unresolved profile -> COMMAND_RECORDS_NOT_AVAILABLE
	missingProf := staticBoundary{profileOK: false}
	_, _, err = sourcerelations.MaterializeVersionFile(ctx, tctx, sourcerelations.ResolveVersionAuthority(ctx, missingProf, missingProf.context(tctx)), outputDir, relPath)
	if !errors.As(err, &tr) || tr.Code != policycode.CommandRecordsNotAvailable {
		t.Fatalf("expected fail-closed COMMAND_RECORDS_NOT_AVAILABLE for missing profile, got %v", err)
	}
	//    (c) explicit empty visible scope -> os.ErrNotExist (never bypasses)
	emptyScope := sourcerelations.VersionAuthority{
		Reach: &recordrelations.Reach{
			Kinds:    recordrelations.AllKinds(),
			Topology: recordrelations.Topology{VisibleRoots: map[string]bool{}},
		},
		AssertReadScope: func(context.Context, string, string, string) error { return nil },
	}
	_, _, err = sourcerelations.MaterializeVersionFile(ctx, tctx, emptyScope, outputDir, relPath)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected os.ErrNotExist for explicit empty visible scope, got %v", err)
	}
	//    (c2) unavailable approval rules or missing read-scope provider -> COMMAND_RECORDS_NOT_AVAILABLE
	unavailableRules := staticBoundary{
		profileOK: true,
		rulesOK:   false,
		reach:     recordrelations.Reach{Kinds: recordrelations.AllKinds()},
	}
	_, _, err = sourcerelations.MaterializeVersionFile(ctx, tctx, sourcerelations.ResolveVersionAuthority(ctx, unavailableRules, unavailableRules.context(tctx)), outputDir, relPath)
	if !errors.As(err, &tr) || tr.Code != policycode.CommandRecordsNotAvailable {
		t.Fatalf("expected COMMAND_RECORDS_NOT_AVAILABLE when approval rules are unavailable, got %v", err)
	}
	missingScope := sourcerelations.VersionAuthority{Reach: auth.Reach}
	_, _, err = sourcerelations.MaterializeVersionFile(ctx, tctx, missingScope, outputDir, relPath)
	if !errors.As(err, &tr) || tr.Code != policycode.CommandRecordsNotAvailable {
		t.Fatalf("expected COMMAND_RECORDS_NOT_AVAILABLE when AssertReadScope is nil, got %v", err)
	}
	//    (d) denied path inside a visible root -> os.ErrNotExist
	deniedPathBoundary := staticBoundary{
		profileOK:   true,
		rulesOK:     true,
		reach:       recordrelations.Reach{Kinds: recordrelations.AllKinds()},
		deniedPaths: map[string]bool{"src/server.go": true},
	}
	_, _, err = sourcerelations.MaterializeVersionFile(ctx, tctx, sourcerelations.ResolveVersionAuthority(ctx, deniedPathBoundary, deniedPathBoundary.context(tctx)), outputDir, relPath)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected os.ErrNotExist for denied path inside visible root, got %v", err)
	}
	//    (e) approval rule revocation (deny or ask on RootKind) -> COMMAND_RECORDS_NOT_AVAILABLE
	revokedByRule := staticBoundary{
		profileOK: true,
		rulesOK:   true,
		reach:     recordrelations.Reach{Kinds: recordrelations.AllKinds()},
		denied:    map[recordrelations.Kind]bool{recordrelations.RootKind: true},
	}
	_, _, err = sourcerelations.MaterializeVersionFile(ctx, tctx, sourcerelations.ResolveVersionAuthority(ctx, revokedByRule, revokedByRule.context(tctx)), outputDir, relPath)
	if !errors.As(err, &tr) || tr.Code != policycode.CommandRecordsNotAvailable {
		t.Fatalf("expected COMMAND_RECORDS_NOT_AVAILABLE after deny rule revocation, got %v", err)
	}
	askedByRule := staticBoundary{
		profileOK: true,
		rulesOK:   true,
		reach:     recordrelations.Reach{Kinds: recordrelations.AllKinds()},
		asked:     map[recordrelations.Kind]bool{recordrelations.RootKind: true},
	}
	_, _, err = sourcerelations.MaterializeVersionFile(ctx, tctx, sourcerelations.ResolveVersionAuthority(ctx, askedByRule, askedByRule.context(tctx)), outputDir, relPath)
	if !errors.As(err, &tr) || tr.Code != policycode.CommandRecordsNotAvailable {
		t.Fatalf("expected COMMAND_RECORDS_NOT_AVAILABLE when RootKind requires approval, got %v", err)
	}
	if tr.Data["records_approval_required"] != true {
		t.Errorf("refusal data = %v, want the missing approval named", tr.Data)
	}

	// 6. Hidden root produces no file and os.ErrNotExist (no leak).
	_, _, err = sourcerelations.MaterializeVersionFile(ctx, tctx, auth, outputDir, "versions/head/secret-root/src/server.go")
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected os.ErrNotExist for hidden root, got %v", err)
	}

	// 7. Unretained version returns VersionNotRetainedError -> READ_PATH_NOT_FOUND with version_not_retained.
	_, _, err = sourcerelations.MaterializeVersionFile(ctx, tctx, auth, outputDir, "versions/nonexistent-ver/app/src/server.go")
	vnr, ok := sourcerelations.IsVersionNotRetained(err)
	if !ok {
		t.Fatalf("expected VersionNotRetainedError, got %v", err)
	}
	rej := vnr.ToolReject("read")
	if rej.Code != policycode.ReadPathNotFound || rej.Data["version_not_retained"] != true {
		t.Fatalf("unexpected ToolReject: %+v", rej)
	}

	// 8. source_lines and source_diff return attributed rows.
	lines, _, err := readers.SourceLines(ctx, recordrelations.Request{Equal: map[string]any{"path": "src/server.go"}})
	testutil.FailErr(t, "read source_lines", err)
	if len(lines) == 0 {
		t.Fatalf("expected non-empty source_lines")
	}
	diffRows, _, err := readers.SourceDiff(ctx, recordrelations.Request{Equal: map[string]any{
		"path":            "src/server.go",
		"base_version_id": *changes[0].VersionId,
		"head_version_id": *changes[1].VersionId,
	}})
	testutil.FailErr(t, "read source_diff", err)
	if len(diffRows) == 0 {
		t.Fatalf("expected non-empty source_diff rows")
	}
}

func TestVersionFilesBranchLineageAndConfinedExternalCleanup(t *testing.T) {
	store, _, outputDir, trunkTC := newLedgerFixture(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)

	branchA, err := sourcebranch.FromKindAndJob(api.SourceWorkspaceKindWorker, "jobA")
	testutil.FailErr(t, "branchA", err)
	branchB, err := sourcebranch.FromKindAndJob(api.SourceWorkspaceKindWorker, "jobB")
	testutil.FailErr(t, "branchB", err)

	// 1. Pre-fork trunk version on src/shared.go.
	testutil.FailErr(t, "trunk v1", store.Record(ctx, sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: "r1", Path: "src/shared.go", EntryKind: sourceledger.EntryKindFile},
		ProjectID:      "p1", BranchID: sourcebranch.Trunk, Op: api.SourceChangeOpCreate,
		Origin: api.SourceChangeOriginUser, After: []byte("trunk-v1\n"), TS: now,
	}))
	trunkPreFork, err := store.History.ResolveHead(ctx, "p1", sourcebranch.Trunk, "r1", "src/shared.go")
	testutil.FailErr(t, "trunk pre-fork head", err)

	// 2. Worker A forks and edits src/shared.go; Worker B edits its own branch.
	testutil.FailErr(t, "worker-a edit", store.Record(ctx, sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: "r1", Path: "src/shared.go", EntryKind: sourceledger.EntryKindFile},
		ProjectID:      "p1", BranchID: branchA, Op: api.SourceChangeOpWrite,
		Origin: api.SourceChangeOriginAgent, SessionID: "sA", JobID: "jobA",
		Before: []byte("trunk-v1\n"), After: []byte("worker-a\n"), TS: now.Add(time.Second),
	}))
	testutil.FailErr(t, "worker-b edit", store.Record(ctx, sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: "r1", Path: "src/shared.go", EntryKind: sourceledger.EntryKindFile},
		ProjectID:      "p1", BranchID: branchB, Op: api.SourceChangeOpWrite,
		Origin: api.SourceChangeOriginAgent, SessionID: "sB", JobID: "jobB",
		Before: []byte("trunk-v1\n"), After: []byte("worker-b\n"), TS: now.Add(2 * time.Second),
	}))

	// 3. POST-FORK trunk edit on src/shared.go AND a post-fork trunk file src/post_fork.go.
	testutil.FailErr(t, "trunk post-fork edit", store.Record(ctx, sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: "r1", Path: "src/shared.go", EntryKind: sourceledger.EntryKindFile},
		ProjectID:      "p1", BranchID: sourcebranch.Trunk, Op: api.SourceChangeOpWrite,
		Origin: api.SourceChangeOriginUser, Before: []byte("trunk-v1\n"), After: []byte("trunk-post-fork\n"), TS: now.Add(3 * time.Second),
	}))
	testutil.FailErr(t, "trunk post-fork file", store.Record(ctx, sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: "r1", Path: "src/post_fork.go", EntryKind: sourceledger.EntryKindFile},
		ProjectID:      "p1", BranchID: sourcebranch.Trunk, Op: api.SourceChangeOpCreate,
		Origin: api.SourceChangeOriginUser, After: []byte("post-fork\n"), TS: now.Add(4 * time.Second),
	}))

	trunkPostFork, err := store.History.ResolveHead(ctx, "p1", sourcebranch.Trunk, "r1", "src/shared.go")
	testutil.FailErr(t, "trunk post-fork head", err)
	trunkPostForkFile, err := store.History.ResolveHead(ctx, "p1", sourcebranch.Trunk, "r1", "src/post_fork.go")
	testutil.FailErr(t, "trunk post-fork file head", err)
	aHead, err := store.History.ResolveHead(ctx, "p1", branchA, "r1", "src/shared.go")
	testutil.FailErr(t, "branchA head", err)
	bHead, err := store.History.ResolveHead(ctx, "p1", branchB, "r1", "src/shared.go")
	testutil.FailErr(t, "branchB head", err)

	auth := positiveAuth("r1")

	// Trunk reader cannot materialize worker-a's private version.
	_, _, err = sourcerelations.MaterializeVersionFile(ctx, trunkTC, auth, outputDir, "versions/"+aHead.VersionID+"/app/src/shared.go")
	if _, ok := sourcerelations.IsVersionNotRetained(err); !ok {
		t.Fatalf("expected trunk reader to be denied worker-a version, got %v", err)
	}

	// Worker-a can read its own branch version AND its actual pre-fork trunk ancestor,
	// but MUST BE DENIED post-fork trunk edits (both on shared.go and post_fork.go) and worker-b's version!
	workerATC := trunkTC
	workerATC.Identity.WorkerJobID = "jobA"
	workerATC.Source.SourceWorkspaceKind = api.SourceWorkspaceKindWorker
	workerATC.Source.WorkerBranchRoot = "/tmp/worker-a"

	if _, _, err := sourcerelations.MaterializeVersionFile(ctx, workerATC, auth, outputDir, "versions/"+aHead.VersionID+"/app/src/shared.go"); err != nil {
		t.Fatalf("worker-a own version failed: %v", err)
	}
	if _, _, err := sourcerelations.MaterializeVersionFile(ctx, workerATC, auth, outputDir, "versions/"+trunkPreFork.VersionID+"/app/src/shared.go"); err != nil {
		t.Fatalf("worker-a pre-fork trunk ancestor failed: %v", err)
	}
	if _, _, err := sourcerelations.MaterializeVersionFile(ctx, workerATC, auth, outputDir, "versions/"+trunkPostFork.VersionID+"/app/src/shared.go"); err == nil {
		t.Fatalf("worker-a unexpectedly read post-fork trunk edit on shared.go")
	}
	if _, _, err := sourcerelations.MaterializeVersionFile(ctx, workerATC, auth, outputDir, "versions/"+trunkPostForkFile.VersionID+"/app/src/post_fork.go"); err == nil {
		t.Fatalf("worker-a unexpectedly read post-fork trunk file post_fork.go")
	}
	if _, _, err := sourcerelations.MaterializeVersionFile(ctx, workerATC, auth, outputDir, "versions/"+bHead.VersionID+"/app/src/shared.go"); err == nil {
		t.Fatalf("worker-a unexpectedly read sibling worker-b version")
	}

	// Installed-program staging + confined cleanup (never chmods symlinks or
	// follows a replaced staging directory!).
	allowAll := staticBoundary{profileOK: true, rulesOK: true, reach: recordrelations.Reach{Kinds: recordrelations.AllKinds()}}
	denyRoot := staticBoundary{profileOK: true, rulesOK: true, reach: recordrelations.Reach{Kinds: map[recordrelations.Kind]bool{recordrelations.SessionKind: true}}}

	_, _, err = sourcerelations.StageExternalVersionArgs(ctx, denyRoot, denyRoot.context(trunkTC), []string{"diff", "@output/versions/" + trunkPreFork.VersionID + "/app/src/shared.go"})
	var tr *toolrejection.ToolReject
	if !errors.As(err, &tr) || tr.Code != policycode.CommandRecordsNotAvailable {
		t.Fatalf("expected COMMAND_RECORDS_NOT_AVAILABLE on withheld external launch, got %v", err)
	}

	argv1, cleanup1, err := sourcerelations.StageExternalVersionArgs(ctx, allowAll, allowAll.context(trunkTC), []string{
		"diff",
		"@output/versions/head/app/src/shared.go",
		"@output/versions/" + trunkPreFork.VersionID + "/app/src/shared.go",
	})
	testutil.FailErr(t, "stage launch 1", err)

	// Attack 1: Simulate program replacing a staged entry with a symlink to an unrelated 0444 file.
	victim := filepath.Join(t.TempDir(), "unrelated.txt")
	testutil.FailErr(t, "write victim", os.WriteFile(victim, []byte("keep-readonly"), 0o444))
	testutil.FailErr(t, "remove staged file", os.Remove(argv1[1]))
	testutil.FailErr(t, "plant symlink in stage", os.Symlink(victim, argv1[1]))

	cleanup1()

	// Unrelated victim file must still exist AND retain its 0444 mode untouched!
	victimInfo, err := os.Lstat(victim)
	testutil.FailErr(t, "stat victim after cleanup", err)
	if victimInfo.Mode().Perm() != 0o444 {
		t.Fatalf("cleanup altered unrelated symlink target mode: got %04o want 0444", victimInfo.Mode().Perm())
	}

	// Attack 2: Simulate program swapping the entire staging directory itself with a
	// symlink to an unrelated directory containing a 0444 file. Guarded cleanup MUST
	// refuse to touch the unrelated directory's contents or modes!
	argvSwap, cleanupSwap, err := sourcerelations.StageExternalVersionArgs(ctx, allowAll, allowAll.context(trunkTC), []string{
		"cat",
		"@output/versions/head/app/src/shared.go",
	})
	testutil.FailErr(t, "stage swap launch", err)
	stageDir := filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(argvSwap[1])))))
	unrelatedDir := t.TempDir()
	unrelatedFile := filepath.Join(unrelatedDir, "precious.txt")
	testutil.FailErr(t, "write unrelated file", os.WriteFile(unrelatedFile, []byte("do-not-delete"), 0o444))
	movedStage := stageDir + ".moved"
	testutil.FailErr(t, "move original stageDir", os.Rename(stageDir, movedStage))
	testutil.FailErr(t, "replace stageDir with symlink to unrelated dir", os.Symlink(unrelatedDir, stageDir))

	cleanupSwap()

	gotUnrelated, err := os.ReadFile(unrelatedFile)
	testutil.FailErr(t, "unrelated file after swapped stageDir cleanup", err)
	if string(gotUnrelated) != "do-not-delete" {
		t.Fatalf("unrelated file corrupted: %q", string(gotUnrelated))
	}
	unrelatedInfo, err := os.Lstat(unrelatedFile)
	testutil.FailErr(t, "stat unrelated file", err)
	if unrelatedInfo.Mode().Perm() != 0o444 {
		t.Fatalf("unrelated file mode altered: got %04o want 0444", unrelatedInfo.Mode().Perm())
	}
	_ = os.Remove(stageDir)
	_ = os.RemoveAll(movedStage)

	// Launch 2 names only head; earlier version path is absent from launch 2's staging dir.
	argv2, cleanup2, err := sourcerelations.StageExternalVersionArgs(ctx, allowAll, allowAll.context(trunkTC), []string{
		"cat",
		"@output/versions/head/app/src/shared.go",
	})
	testutil.FailErr(t, "stage launch 2", err)
	defer cleanup2()
	if _, err := os.Stat(argv2[1]); err != nil {
		t.Fatalf("launch 2 arg 1 missing: %v", err)
	}
	unrequestedInLaunch2 := filepath.Join(filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(argv2[1])))), trunkPreFork.VersionID, "app", "src", "shared.go")
	if _, err := os.Stat(unrequestedInLaunch2); !os.IsNotExist(err) {
		t.Fatalf("launch 2 exposed unrequested version file: %v", err)
	}
}

type failingGitHistory struct {
	err error
}

func (f failingGitHistory) GitTransitionsByIDs(context.Context, []string) (map[string]sourceledger.GitTransition, error) {
	return nil, f.err
}

func (f failingGitHistory) GitTransitionsBetween(context.Context, string, int64, int64, int) ([]sourceledger.GitTransition, error) {
	return nil, f.err
}

func TestSourceChangesPropagatesGitTransitionErrors(t *testing.T) {
	store, sqlDB, _, tctx := newLedgerFixture(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)

	// Seed a git transition row and record an effect referencing it.
	const trID = "gt-1"
	fromCommit, toCommit := strings.Repeat("a", 40), strings.Repeat("b", 40)
	_, err := sqlDB.ExecContext(ctx, `
		INSERT INTO source_git_transitions (id, project_id, root_id, kind, from_commit, to_commit, from_ref, to_ref, ordinal, observed_ts)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, trID, "p1", "r1", "checkout", fromCommit, toCommit, "main", "feat", 1, now.Format(time.RFC3339))
	testutil.FailErr(t, "seed git transition", err)
	testutil.FailErr(t, "record effect with git transition", store.Record(ctx, sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: "r1", Path: "src/git.go", EntryKind: sourceledger.EntryKindFile},
		ProjectID:      "p1", Op: api.SourceChangeOpCreate, Origin: api.SourceChangeOriginExternal,
		GitTransitionID: trID, After: []byte("package g\n"), TS: now,
	}))

	// The ids join git_commits, so they are whole.
	whole := &recordrelations.Readers{}
	sourcerelations.BindRoot(whole, sourcerelations.RootConfig{
		ProjectID: "p1", SessionID: "s1", Root: tctx.Source.Roots[0], AllRoots: tctx.Source.Roots,
		Branch: sourcebranch.Trunk, History: tctx.Source.History, Readable: everyPath,
	})
	rows, _, err := whole.SourceChanges(ctx, recordrelations.Request{Equal: map[string]any{"path": "src/git.go"}})
	testutil.FailErr(t, "read git transition", err)
	if len(rows) != 1 || rows[0].GitFromCommit == nil || *rows[0].GitFromCommit != fromCommit || rows[0].GitToCommit == nil || *rows[0].GitToCommit != toCommit {
		t.Fatalf("git transition = %+v, want %s to %s", rows, fromCommit, toCommit)
	}

	sentinel := errors.New("git transition store offline")
	failingHistory := tctx.Source.History
	failingHistory.Git = failingGitHistory{err: sentinel}

	readers := &recordrelations.Readers{}
	sourcerelations.BindRoot(readers, sourcerelations.RootConfig{
		ProjectID: "p1",
		SessionID: "s1",
		Root:      tctx.Source.Roots[0],
		AllRoots:  tctx.Source.Roots,
		Branch:    sourcebranch.Trunk,
		History:   failingHistory,
		Readable:  everyPath,
	})
	_, _, err = readers.SourceChanges(ctx, recordrelations.Request{})
	var gtErr *sourcerelations.GitTransitionLoadError
	if !errors.As(err, &gtErr) || !errors.Is(err, sentinel) {
		t.Fatalf("expected GitTransitionLoadError wrapping sentinel, got %v", err)
	}
}
