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
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/sourcerelations"
	"github.com/lycaon/lycaon/pkg/api"
)

type allowAllApprovalGate struct{ hitl.ApprovalGate }

func (allowAllApprovalGate) Evaluate(context.Context, hitl.ProposedAction) (*hitl.ApprovalResult, error) {
	return nil, nil
}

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
		Host:     tools.InvocationHost{SessionOutputDir: outputDir, RecordsApprovalGate: allowAllApprovalGate{}},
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
	deniedPaths map[string]bool
}

func (s staticBoundary) ProfileRecordsReach(_ context.Context, _, _ string, top recordrelations.Topology) (recordrelations.Reach, bool) {
	if !s.profileOK {
		return recordrelations.Reach{}, false
	}
	out := s.reach
	out.Topology = top
	return out, true
}

func (s staticBoundary) RecordsReach(_ context.Context, _, _ string, denied, asked map[recordrelations.Kind]bool, top recordrelations.Topology) (recordrelations.Reach, bool) {
	if !s.profileOK {
		return recordrelations.Reach{}, false
	}
	out := s.reach
	if len(denied) > 0 {
		out.DeniedKinds = denied
	}
	if len(asked) > 0 {
		out.AskKinds = asked
	}
	out.Topology = top
	return out, true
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

const serverEdited = "package srv\n\nfunc Run() { println(\"ok\") }\n"

// versionFixture holds src/server.go as the user created it and then as the
// session edited it. editedPath is the edited version's path below the output
// folder.
type versionFixture struct {
	outputDir  string
	tctx       tools.ToolContext
	readers    *recordrelations.Readers
	created    recordrelations.SourceChangesRow
	edited     recordrelations.SourceChangesRow
	editedPath string
}

func newVersionFixture(t *testing.T) *versionFixture {
	t.Helper()
	store, _, outputDir, tctx := newLedgerFixture(t)
	now := time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)
	created := []byte("package srv\n\nfunc Run() {}\n")
	location := sourceledger.RecordLocation{RootID: "r1", Path: "src/server.go", EntryKind: sourceledger.EntryKindFile}
	testutil.FailErr(t, "create", store.Record(t.Context(), sourceledger.RecordInput{
		RecordLocation: location,
		ProjectID:      "p1", Op: api.SourceChangeOpCreate, Origin: api.SourceChangeOriginUser,
		After: created, TS: now,
	}))
	testutil.FailErr(t, "edit", store.Record(t.Context(), sourceledger.RecordInput{
		RecordLocation: location,
		ProjectID:      "p1", Op: api.SourceChangeOpWrite, Origin: api.SourceChangeOriginAgent,
		SessionID: "s1", Turn: 1, ToolName: "edit",
		Before: created, After: []byte(serverEdited), TS: now.Add(time.Second),
	}))

	f := &versionFixture{outputDir: outputDir, tctx: tctx, readers: &recordrelations.Readers{}}
	f.tctx.Host.RecordsApprovalGate = allowAllApprovalGate{}
	sourcerelations.BindRoot(f.readers, sourcerelations.RootConfig{
		ProjectID: "p1",
		SessionID: "s1",
		Root:      tctx.Source.Roots[0],
		AllRoots:  tctx.Source.Roots,
		Branch:    sourcebranch.Trunk,
		OutputDir: outputDir,
		History:   tctx.Source.History,
		Readable:  everyPath,
	})
	changes, gaps, err := f.readers.SourceChanges(t.Context(), recordrelations.Request{Equal: map[string]any{"path": "src/server.go"}})
	testutil.FailErr(t, "read source_changes", err)
	if len(gaps) != 0 {
		t.Fatalf("settled history reported gaps: %+v", gaps)
	}
	if len(changes) != 2 {
		t.Fatalf("expected 2 source_changes rows, got %d", len(changes))
	}
	f.created, f.edited = changes[0], changes[1]
	if f.edited.VersionPath == nil || f.edited.ParentVersionPath == nil {
		t.Fatalf("expected non-NULL version paths for retained versions, got %+v", f.edited)
	}
	var ok bool
	f.editedPath, ok = sourcerelations.StoredVersionRel(outputDir, *f.edited.VersionPath)
	if !ok {
		t.Fatalf("failed to parse version path %q", *f.edited.VersionPath)
	}
	return f
}

// materializeEdited writes the edited version and requires a regular read-only file.
func (f *versionFixture) materializeEdited(t *testing.T) (string, string) {
	t.Helper()
	path, meta, err := sourcerelations.MaterializeVersionFile(t.Context(), f.tctx, positiveAuth("r1"), f.outputDir, f.editedPath)
	testutil.FailErr(t, "materialize version", err)
	info, err := os.Lstat(path)
	testutil.FailErr(t, "lstat materialized file", err)
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o222 != 0 {
		t.Fatalf("expected a regular read-only file, got mode %v", info.Mode())
	}
	return path, meta.VersionID
}

func TestSourceChangesNameVersionsWithoutWritingThem(t *testing.T) {
	f := newVersionFixture(t)
	if f.created.Actor != "user" || f.edited.Actor != "you" {
		t.Fatalf("unexpected actors: %q, %q", f.created.Actor, f.edited.Actor)
	}
	if _, err := os.Stat(filepath.Join(f.outputDir, "versions")); !os.IsNotExist(err) {
		t.Fatalf("query created version file unexpectedly: %v", err)
	}
}

func TestMaterializedVersionReplacesACachedEntryThatIsNotReadOnly(t *testing.T) {
	f := newVersionFixture(t)
	path, versionID := f.materializeEdited(t)
	body, err := os.ReadFile(path)
	testutil.FailErr(t, "read materialized file", err)
	if string(body) != serverEdited {
		t.Fatalf("unexpected materialized content: %q", string(body))
	}
	if versionID != *f.edited.VersionId {
		t.Fatalf("materialized version %q, want %q", versionID, *f.edited.VersionId)
	}

	testutil.FailErr(t, "make cached file writable", os.Chmod(path, 0o644))
	f.materializeEdited(t)

	// The link leads to the same bytes, so only the entry's kind gives it away.
	decoy := filepath.Join(t.TempDir(), "decoy.go")
	testutil.FailErr(t, "write decoy", os.WriteFile(decoy, body, 0o444))
	testutil.FailErr(t, "remove original", os.Remove(path))
	testutil.FailErr(t, "plant symlink", os.Symlink(decoy, path))
	f.materializeEdited(t)
}

func TestCachedVersionStillNeedsCurrentAuthority(t *testing.T) {
	f := newVersionFixture(t)
	f.materializeEdited(t)
	resolve := func(boundary staticBoundary) sourcerelations.VersionAuthority {
		return sourcerelations.ResolveVersionAuthority(t.Context(), boundary, f.tctx)
	}
	for _, tc := range []struct {
		name      string
		authority sourcerelations.VersionAuthority
		// hidden refusals look like a missing file; the rest name the refusal.
		hidden         bool
		approvalNeeded bool
		code           policycode.Code
	}{
		{name: "no evaluator", authority: sourcerelations.ResolveVersionAuthority(t.Context(), nil, f.tctx)},
		{name: "unresolved profile", authority: resolve(staticBoundary{})},
		{name: "no visible root", authority: positiveAuth(), hidden: true},
		{name: "no read scope", authority: sourcerelations.VersionAuthority{Reach: positiveAuth("r1").Reach}},
		{name: "path denied in a visible root", authority: resolve(staticBoundary{profileOK: true, reach: recordrelations.Reach{Kinds: recordrelations.AllKinds()}, deniedPaths: map[string]bool{"src/server.go": true}}), code: policycode.SurveyPathEscape},
		{name: "root records denied", authority: resolve(staticBoundary{profileOK: true, reach: recordrelations.Reach{Kinds: recordrelations.AllKinds(), DeniedKinds: map[recordrelations.Kind]bool{recordrelations.RootKind: true}}})},
		{name: "root records need approval", authority: resolve(staticBoundary{profileOK: true, reach: recordrelations.Reach{Kinds: recordrelations.AllKinds(), AskKinds: map[recordrelations.Kind]bool{recordrelations.RootKind: true}}}), approvalNeeded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := sourcerelations.MaterializeVersionFile(t.Context(), f.tctx, tc.authority, f.outputDir, f.editedPath)
			if tc.hidden {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("expected os.ErrNotExist, got %v", err)
				}
				return
			}
			want := tc.code
			if want == (policycode.Code{}) {
				want = policycode.CommandRecordsNotAvailable
			}
			var tr *toolrejection.ToolReject
			if !errors.As(err, &tr) || tr.Code != want {
				t.Fatalf("expected %s, got %v", want, err)
			}
		})
	}
}

func TestUnavailableVersionProfileUsesSessionRole(t *testing.T) {
	f := newVersionFixture(t)
	for parent, reader := range map[string]string{"": "person", "parent": "coordinator"} {
		tc := f.tctx
		tc.Identity.ParentSessionID = parent
		auth := sourcerelations.ResolveVersionAuthority(t.Context(), staticBoundary{}, tc)
		_, _, err := sourcerelations.MaterializeVersionFile(t.Context(), tc, auth, f.outputDir, f.editedPath)
		var refusal *toolrejection.ToolReject
		if !errors.As(err, &refusal) || refusal.Code != policycode.CommandRecordsNotAvailable || refusal.Data["records_reader"] != reader {
			t.Fatalf("parent %q: expected referral to %s, got %+v", parent, reader, refusal)
		}
	}
}

func TestVersionOfAHiddenRootReadsAsMissing(t *testing.T) {
	f := newVersionFixture(t)
	_, _, err := sourcerelations.MaterializeVersionFile(t.Context(), f.tctx, positiveAuth("r1"), f.outputDir, "versions/head/secret-root/src/server.go")
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected os.ErrNotExist for hidden root, got %v", err)
	}
}

func TestUnretainedVersionIsReportedAsNotRetained(t *testing.T) {
	f := newVersionFixture(t)
	_, _, err := sourcerelations.MaterializeVersionFile(t.Context(), f.tctx, positiveAuth("r1"), f.outputDir, "versions/nonexistent-ver/app/src/server.go")
	vnr, ok := sourcerelations.IsVersionNotRetained(err)
	if !ok {
		t.Fatalf("expected VersionNotRetainedError, got %v", err)
	}
	rej := vnr.ToolReject("read")
	if rej.Code != policycode.ReadPathNotFound || rej.Data["version_not_retained"] != true {
		t.Fatalf("unexpected ToolReject: %+v", rej)
	}
}

func TestSourceLinesAndDiffReadTheRecordedVersions(t *testing.T) {
	f := newVersionFixture(t)
	lines, _, err := f.readers.SourceLines(t.Context(), recordrelations.Request{Equal: map[string]any{"path": "src/server.go"}})
	testutil.FailErr(t, "read source_lines", err)
	if len(lines) == 0 {
		t.Fatal("expected non-empty source_lines")
	}
	diffRows, _, err := f.readers.SourceDiff(t.Context(), recordrelations.Request{Equal: map[string]any{
		"path":            "src/server.go",
		"base_version_id": *f.created.VersionId,
		"head_version_id": *f.edited.VersionId,
	}})
	testutil.FailErr(t, "read source_diff", err)
	if len(diffRows) == 0 {
		t.Fatal("expected non-empty source_diff rows")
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
	allowAll := staticBoundary{profileOK: true, reach: recordrelations.Reach{Kinds: recordrelations.AllKinds()}}
	denyRoot := staticBoundary{profileOK: true, reach: recordrelations.Reach{Kinds: map[recordrelations.Kind]bool{recordrelations.SessionKind: true}}}

	_, _, err = sourcerelations.StageExternalVersionArgs(ctx, denyRoot, trunkTC, []string{"diff", "@output/versions/" + trunkPreFork.VersionID + "/app/src/shared.go"})
	var tr *toolrejection.ToolReject
	if !errors.As(err, &tr) || tr.Code != policycode.CommandRecordsNotAvailable {
		t.Fatalf("expected COMMAND_RECORDS_NOT_AVAILABLE on withheld external launch, got %v", err)
	}

	argv1, cleanup1, err := sourcerelations.StageExternalVersionArgs(ctx, allowAll, trunkTC, []string{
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
	argvSwap, cleanupSwap, err := sourcerelations.StageExternalVersionArgs(ctx, allowAll, trunkTC, []string{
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
	argv2, cleanup2, err := sourcerelations.StageExternalVersionArgs(ctx, allowAll, trunkTC, []string{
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

type stubVersionAttributionHistory struct {
	tools.SourceFileHistory
	attribution map[string]sourceledger.AttributionResult
}

func (s stubVersionAttributionHistory) OpenSourceHistoryView(ctx context.Context, h tools.SourceHistory) (tools.SourceHistory, func() error, error) {
	base := h
	base.Files = s.SourceFileHistory
	opened, closeView, err := base.OpenReadView(ctx)
	if err != nil {
		return tools.SourceHistory{}, closeView, err
	}
	opened.Files = stubVersionAttributionHistory{
		SourceFileHistory: opened.Files,
		attribution:       s.attribution,
	}
	return opened, closeView, nil
}

func (s stubVersionAttributionHistory) VersionAttribution(_ context.Context, _, versionID string) (sourceledger.AttributionResult, bool, error) {
	res, ok := s.attribution[versionID]
	return res, ok, nil
}

func TestSourceDiffSharedLineAuthorIsOrderIndependent(t *testing.T) {
	store, _, _, tctx := newLedgerFixture(t)
	ctx := t.Context()
	loc := sourceledger.RecordLocation{RootID: "r1", Path: "shared.txt"}
	testutil.FailErr(t, "record base version", store.Record(ctx, sourceledger.RecordInput{
		RecordLocation: loc,
		ProjectID:      "p1",
		SessionID:      "s1",
		Origin:         api.SourceChangeOriginUser,
		Op:             api.SourceChangeOpCreate,
		After:          []byte("old\n"),
	}))
	baseHead, err := store.History.ResolveHead(ctx, "p1", sourcebranch.Trunk, "r1", "shared.txt")
	testutil.FailErr(t, "resolve base head", err)
	testutil.FailErr(t, "record edited version", store.Record(ctx, sourceledger.RecordInput{
		RecordLocation: loc,
		ProjectID:      "p1",
		SessionID:      "s1",
		Origin:         api.SourceChangeOriginAgent,
		Op:             api.SourceChangeOpWrite,
		Before:         []byte("old\n"),
		After:          []byte("shared line\n"),
	}))
	editedHead, err := store.History.ResolveHead(ctx, "p1", sourcebranch.Trunk, "r1", "shared.txt")
	testutil.FailErr(t, "resolve edited head", err)

	userInterval := sourceledger.AttributionInterval{
		StartLine: 1, EndLine: 1,
		Origin: api.SourceChangeOriginUser, SessionID: "s1",
	}
	agentInterval := sourceledger.AttributionInterval{
		StartLine: 1, EndLine: 1,
		Origin: api.SourceChangeOriginAgent, SessionID: "s1",
	}

	cases := []struct {
		name      string
		intervals []sourceledger.AttributionInterval
		wantActor string
	}{
		{
			name:      "user then agent produces mixed",
			intervals: []sourceledger.AttributionInterval{userInterval, agentInterval},
			wantActor: string(sourceledger.ActorMixed),
		},
		{
			name:      "agent then user produces mixed",
			intervals: []sourceledger.AttributionInterval{agentInterval, userInterval},
			wantActor: string(sourceledger.ActorMixed),
		},
		{
			name:      "same class control stays user",
			intervals: []sourceledger.AttributionInterval{userInterval, userInterval},
			wantActor: string(sourceledger.ActorUser),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hist := tctx.Source.History
			hist.Files = stubVersionAttributionHistory{
				SourceFileHistory: tctx.Source.History.Files,
				attribution: map[string]sourceledger.AttributionResult{
					editedHead.VersionID: {Intervals: tc.intervals},
				},
			}
			readers := &recordrelations.Readers{}
			sourcerelations.BindRoot(readers, sourcerelations.RootConfig{
				ProjectID: "p1",
				SessionID: "s1",
				Root:      tctx.Source.Roots[0],
				AllRoots:  tctx.Source.Roots,
				Branch:    sourcebranch.Trunk,
				History:   hist,
				Readable:  everyPath,
			})
			rows, _, err := readers.SourceDiff(ctx, recordrelations.Request{Equal: map[string]any{
				"path":            "shared.txt",
				"base_version_id": baseHead.VersionID,
				"head_version_id": editedHead.VersionID,
			}})
			testutil.FailErr(t, "read source_diff", err)
			var addedActor string
			for _, row := range rows {
				if row.Op == "+" && row.Actor != nil {
					addedActor = *row.Actor
				}
			}
			if addedActor != tc.wantActor {
				t.Fatalf("added line actor = %q, want %q", addedActor, tc.wantActor)
			}
		})
	}
}
