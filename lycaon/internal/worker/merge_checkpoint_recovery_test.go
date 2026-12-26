package worker

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestEmptyCheckpointPromotionRollsBackRefsOnCommitFailure(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "store.db")
	store := NewSQLStore(sqlDB)
	queueServices := NewSQLServices(sqlDB, 8)
	queue := queueServices.Queue
	primary := t.TempDir()
	testdbseed.InsertSessionWithRoot(t, sqlDB, "parent", testdbseed.DefaultProjectID, primary)
	id, err := queue.Enqueue(ctx, api.WorkerTask{ID: "refs-only", ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: primary, AgentType: "implementer", Prompt: "checkpoint", Brief: "retain refs", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}})
	testutil.FailErr(t, "enqueue worker", err)

	overlay := filepath.Join(testbaseline.DataDir(t, sqlDB), "worker-branches", id)
	baseline := testbaseline.Durable(t, "root", sqlDB, id, primary)
	cpStore := openRecoveryCheckpointStore(t)
	core, err := layeredfs.New(layeredfs.Config{ViewID: "refs-only", BackingDir: t.TempDir(), Roots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: primary, IsPrimary: true}}})
	testutil.FailErr(t, "worker view", err)
	defer func() { _ = core.ReleaseView() }()
	testutil.FailErr(t, "target object directory", os.MkdirAll(filepath.Join(primary, ".git/objects"), 0755))
	oid, err := gittest.WriteLooseObject(checkpoint.CheckpointGitObjectsDir(cpStore.RootDir(), "refs-only", ""), "blob", []byte("retained object"))
	testutil.FailErr(t, "checkpoint object", err)
	publisher, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{Core: core, Store: cpStore, WorkerID: id, TaskID: id, ProjectID: testdbseed.DefaultProjectID})
	testutil.FailErr(t, "publisher", err)
	_, err = publisher.Publish(ctx, checkpoint.PublishRequest{CheckpointID: "refs-only", Trigger: checkpoint.TriggerWorkerCompletion, PrivateGit: checkpoint.PrivateGitSnapshot{Refs: map[string]string{"refs/heads/feature": oid}}})
	testutil.FailErr(t, "publish refs checkpoint", err)
	bindRecoveryCheckpoint(t, overlay, primary, cpStore, "refs-only")
	_, err = store.SetWorkerWorkspace(ctx, id, overlay, baseline)
	testutil.FailErr(t, "bind worker", err)
	testutil.FailErr(t, "pending worker", queueServices.Promotions.SetMergeStatus(ctx, id, api.WorkerMergeStatusPending))
	svc := &MergeService{Queue: queue, Branches: queue.Branches, Store: queueServices.Promotions, DataDir: t.TempDir()}
	_, err = sqlDB.ExecContext(ctx, `CREATE TRIGGER reject_refs_completion BEFORE UPDATE OF merge_status ON worker_jobs WHEN NEW.merge_status='merged' BEGIN SELECT RAISE(ABORT,'reject refs completion'); END`)
	testutil.FailErr(t, "completion fault", err)
	if _, err = svc.PromoteOverlay(ctx, "parent", id, api.PromoteOverlayInput{}); err == nil {
		t.Fatal("refs-only promotion ignored SQL failure")
	}
	for _, ref := range []string{"refs/lycaon/workers/refs-only/heads/feature", "refs/lycaon/checkpoints/refs-only/heads/feature"} {
		if _, err := os.Lstat(filepath.Join(primary, ".git", ref)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("refs-only rollback retained %s: %v", ref, err)
		}
	}
	if task, ok := queue.Get(id); !ok || task.MergeStatus != api.WorkerMergeStatusPending {
		t.Fatalf("refs-only rollback status=%+v", task)
	}
	_, err = sqlDB.ExecContext(ctx, `DROP TRIGGER reject_refs_completion`)
	testutil.FailErr(t, "remove completion fault", err)
	result, err := svc.PromoteOverlay(ctx, "parent", id, api.PromoteOverlayInput{})
	testutil.FailErr(t, "retry refs-only promotion", err)
	if result.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("refs-only retry status=%s", result.Status)
	}
}

// bindRecoveryCheckpoint names a published checkpoint as a branch's result, as completion does.
func bindRecoveryCheckpoint(t *testing.T, branch, source string, store *checkpoint.Store, checkpointID string) {
	t.Helper()
	meta := workspace.JobMeta{Roots: []workspace.JobMetaRoot{{ID: "primary", Label: "primary", Path: source, IsPrimary: true}}, SnapshotComplete: true}
	meta.LastPublishedCheckpointID, meta.CheckpointStoreDir = checkpointID, store.RootDir()
	testutil.FailErr(t, "record branch checkpoint", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(filepath.Clean(branch)), meta))
}

func openRecoveryCheckpointStore(t *testing.T) *checkpoint.Store {
	t.Helper()
	store, err := checkpoint.NewStore(filepath.Join(enginepaths.WorkerRecoveryRootUnder(t.TempDir()), "checkpoints"))
	testutil.FailErr(t, "open recovery checkpoint store", err)
	return store
}

func TestCheckpointPromotionSingleStageCleanAndStage1Resolutions(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "store.db")
	store := NewSQLStore(sqlDB)
	queueServices := NewSQLServices(sqlDB, 8)
	queue := queueServices.Queue
	primary := t.TempDir()
	secondary := t.TempDir()
	testdbseed.InsertSessionWithRoot(t, sqlDB, "parent-dedup", testdbseed.DefaultProjectID, primary)

	testutil.FailErr(t, "seed app.go", os.WriteFile(filepath.Join(primary, "app.go"), []byte("package app\n\nfunc A() int { return 1 }\n\nfunc B() int { return 2 }\n"), 0o644))
	testutil.FailErr(t, "seed obsolete.txt", os.WriteFile(filepath.Join(primary, "obsolete.txt"), []byte("delete-me\n"), 0o644))
	testutil.FailErr(t, "seed exec.sh", os.WriteFile(filepath.Join(primary, "exec.sh"), []byte("#!/bin/sh\necho hi\n"), 0o644))
	testutil.FailErr(t, "seed replaced dir", os.MkdirAll(filepath.Join(primary, "replaced"), 0o755))
	testutil.FailErr(t, "seed replaced/child.txt", os.WriteFile(filepath.Join(primary, "replaced", "child.txt"), []byte("child\n"), 0o644))
	testutil.FailErr(t, "seed conflict.txt", os.WriteFile(filepath.Join(primary, "conflict.txt"), []byte("base-v1\n"), 0o644))

	jobID, err := queue.Enqueue(ctx, api.WorkerTask{
		ID: "job-cp-dedup", ParentSessionID: "parent-dedup", ProjectID: testdbseed.DefaultProjectID,
		WorkspacePath: primary, AgentType: "implementer", Prompt: "dedup", Brief: "dedup stage1/stage2",
		Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite},
	})
	testutil.FailErr(t, "enqueue worker", err)

	overlay := filepath.Join(testbaseline.DataDir(t, sqlDB), "worker-branches", jobID)
	testutil.FailErr(t, "mkdir overlay", os.MkdirAll(overlay, 0o755))
	baseline := testbaseline.Durable(t, "root", sqlDB, jobID, primary)
	cpStore := openRecoveryCheckpointStore(t)

	core, err := layeredfs.New(layeredfs.Config{
		ViewID: "view-dedup", BackingDir: t.TempDir(),
		Roots: []layeredfs.RootSpec{
			{ID: "primary", Label: "primary", TrunkPath: primary, IsPrimary: true},
			{ID: "docs", Label: "docs", TrunkPath: secondary},
		},
	})
	testutil.FailErr(t, "new core", err)
	defer func() { _ = core.ReleaseView() }()

	_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "app.go"}, []byte("package app\n\nfunc A() int { return 1 }\n\nfunc B() int { return 22 }\n"), 0o644)
	testutil.FailErr(t, "worker app.go", err)
	rawBin := []byte{0xff, 0xfe, 0x00, 0x01, 0x80}
	_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "bin.dat"}, rawBin, 0o640)
	testutil.FailErr(t, "worker bin.dat", err)
	testutil.FailErr(t, "worker remove obsolete.txt", core.RemoveAll(layeredfs.QualifiedPath{RootID: "primary", Rel: "obsolete.txt"}))
	_, err = core.SetAttr(layeredfs.QualifiedPath{RootID: "primary", Rel: "exec.sh"}, layeredfs.SetAttrRequest{Mode: new(fs.FileMode(0o755))})
	testutil.FailErr(t, "worker chmod exec.sh", err)
	testutil.FailErr(t, "worker remove replaced dir", core.RemoveAll(layeredfs.QualifiedPath{RootID: "primary", Rel: "replaced"}))
	_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "replaced"}, []byte("now-a-file\n"), 0o644)
	testutil.FailErr(t, "worker write replaced file", err)
	_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "conflict.txt"}, []byte("worker-v2\n"), 0o644)
	testutil.FailErr(t, "worker conflict.txt", err)
	_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "docs", Rel: "guide.md"}, []byte("# Guide\n"), 0o644)
	testutil.FailErr(t, "worker @docs/guide.md", err)

	pub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
		Core: core, Store: cpStore, WorkerID: jobID, TaskID: jobID, ProjectID: testdbseed.DefaultProjectID,
	})
	testutil.FailErr(t, "publisher", err)
	_, err = pub.Publish(ctx, checkpoint.PublishRequest{CheckpointID: "chk-dedup-1", Trigger: checkpoint.TriggerWorkerCompletion})
	testutil.FailErr(t, "publish", err)

	meta := workspace.JobMeta{
		Roots: []workspace.JobMetaRoot{
			{ID: "primary", Label: "primary", Path: primary, IsPrimary: true},
			{ID: "docs", Label: "docs", Path: secondary},
		},
		SnapshotComplete: true,
	}
	meta.LastPublishedCheckpointID, meta.CheckpointStoreDir = "chk-dedup-1", cpStore.RootDir()
	testutil.FailErr(t, "write job meta", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(filepath.Clean(overlay)), meta))
	_, err = store.SetWorkerWorkspace(ctx, jobID, overlay, baseline)
	testutil.FailErr(t, "bind worker", err)
	testutil.FailErr(t, "pending worker", queueServices.Promotions.SetMergeStatus(ctx, jobID, api.WorkerMergeStatusPending))

	// Advance trunk on app.go (clean 3-way merge) and conflict.txt (overlapping conflict).
	testutil.FailErr(t, "trunk app.go", os.WriteFile(filepath.Join(primary, "app.go"), []byte("package app\n\nfunc A() int { return 10 }\n\nfunc B() int { return 2 }\n"), 0o644))
	testutil.FailErr(t, "trunk conflict.txt", os.WriteFile(filepath.Join(primary, "conflict.txt"), []byte("trunk-v2\n"), 0o644))

	svc := &MergeService{Queue: queue, Branches: queue.Branches, Store: queueServices.Promotions, DataDir: t.TempDir()}
	_, err = svc.PreviewForSession(ctx, "parent-dedup", jobID, "summary", nil)
	testutil.FailErr(t, "PreviewForSession", err)

	resInput := api.PromoteOverlayInput{
		Resolutions: []api.WorkerPromoteResolution{{Path: "conflict.txt", Action: api.WorkerPromoteResolutionActionKeepTheirs}},
	}
	_, err = sqlDB.ExecContext(ctx, `CREATE TRIGGER reject_dedup_completion BEFORE UPDATE OF merge_status ON worker_jobs WHEN NEW.merge_status='merged' BEGIN SELECT RAISE(ABORT,'reject dedup completion'); END`)
	testutil.FailErr(t, "install trigger", err)
	if _, err := svc.PromoteOverlay(ctx, "parent-dedup", jobID, resInput); err == nil || !strings.Contains(err.Error(), "reject dedup completion") {
		t.Fatalf("PromoteOverlay with SQL trigger = %v, want reject dedup completion", err)
	}
	// Verify full rollback of both Stage-1 resolution and Stage-2 checkpoint effects.
	if got, _ := os.ReadFile(filepath.Join(primary, "conflict.txt")); string(got) != "trunk-v2\n" {
		t.Fatalf("conflict.txt after rollback = %q, want trunk-v2", got)
	}
	if _, err := os.Stat(filepath.Join(primary, "obsolete.txt")); err != nil {
		t.Fatalf("obsolete.txt missing after rollback: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(secondary, "guide.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("secondary guide.md survived rollback: %v", err)
	}

	_, err = sqlDB.ExecContext(ctx, `DROP TRIGGER reject_dedup_completion`)
	testutil.FailErr(t, "drop trigger", err)
	_, err = svc.PreviewForSession(ctx, "parent-dedup", jobID, "summary", nil)
	testutil.FailErr(t, "refresh PreviewForSession", err)
	out, err := svc.PromoteOverlay(ctx, "parent-dedup", jobID, resInput)
	testutil.FailErr(t, "PromoteOverlay retry", err)
	if out.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("status = %q, want merged", out.Status)
	}
	if got, err := os.ReadFile(filepath.Join(primary, "app.go")); err != nil || string(got) != "package app\n\nfunc A() int { return 10 }\n\nfunc B() int { return 22 }\n" {
		t.Fatalf("merged app.go = %q (err=%v)", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(primary, "bin.dat")); err != nil || !bytes.Equal(got, rawBin) {
		t.Fatalf("bin.dat = %x (err=%v), want %x", got, err, rawBin)
	}
	if _, err := os.Lstat(filepath.Join(primary, "obsolete.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("obsolete.txt survived delete promotion: %v", err)
	}
	if info, err := os.Stat(filepath.Join(primary, "exec.sh")); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("exec.sh mode = %v (err=%v), want 0755", info, err)
	}
	if got, err := os.ReadFile(filepath.Join(primary, "replaced")); err != nil || string(got) != "now-a-file\n" {
		t.Fatalf("structural replaced = %q (err=%v), want now-a-file", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(primary, "conflict.txt")); err != nil || string(got) != "worker-v2\n" {
		t.Fatalf("resolved conflict.txt = %q (err=%v), want worker-v2", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(secondary, "guide.md")); err != nil || string(got) != "# Guide\n" {
		t.Fatalf("secondary guide.md = %q (err=%v)", got, err)
	}
}

func TestFailedCheckpointListingKeepsTheResult(t *testing.T) {
	for _, when := range []string{"plan", "finish", "empty"} {
		t.Run(when, func(t *testing.T) {
			seed := func(t *testing.T, file string) { writeProject(t, file, "base\n") }
			edit := workerWrites("worker\n")
			if when == "empty" {
				edit = func(*testing.T, *layeredfs.Core) {}
			}
			result := newSharedFileResult(t, seed, edit, func(*testing.T, string) {})
			task, ok := result.queue.Get(result.jobID)
			if !ok {
				t.Fatal("pending checkpoint missing")
			}
			meta := enginepaths.MetaDirForBranchRoot(task.WorkspaceRoot)
			broken := false
			fail := func() {
				if broken {
					t.Fatal("plan continued with inaccessible topology")
				}
				if when == "finish" {
					got, err := os.ReadFile(result.file)
					testutil.FailErr(t, "read applied file", err)
					if string(got) != "worker\n" {
						t.Fatalf("expected change before final listing, got %q", got)
					}
				}
				testutil.FailErr(t, "move checkpoint record", os.Rename(meta, meta+".held"))
				broken = true
			}
			if when == "plan" {
				fail()
			} else {
				result.service.Sessions = interruptAfterWrite{MergeSessionLister: result.queue, interrupt: func(context.Context) { fail() }}
			}
			out, err := result.service.PromoteOverlay(t.Context(), "parent", result.jobID, api.PromoteOverlayInput{})
			if !broken || err == nil || out.Status == api.WorkerMergeStatusMerged || out.OverlayPromotion != nil {
				t.Fatalf("broken %v, promotion %s, error %v", broken, out.Status, err)
			}
			testutil.FailErr(t, "restore checkpoint record", os.Rename(meta+".held", meta))
			got, err := os.ReadFile(result.file)
			testutil.FailErr(t, "read project after failed listing", err)
			if string(got) != "base\n" {
				t.Fatalf("project left changed: %q", got)
			}
			pending, ok := result.queue.Get(result.jobID)
			if !ok || pending.MergeStatus != api.WorkerMergeStatusPending || pending.WorkspaceRoot != task.WorkspaceRoot {
				t.Fatalf("pending checkpoint lost: %+v", pending)
			}
			if _, err := os.Stat(task.WorkspaceRoot); err != nil {
				t.Fatalf("worker folder unavailable: %v", err)
			}
		})
	}
}

func TestCheckpointDistinguishesLiteralAndQualifiedPaths(t *testing.T) {
	for _, action := range []api.WorkerPromoteResolutionAction{api.WorkerPromoteResolutionActionKeepTheirs, api.WorkerPromoteResolutionActionDrop} {
		t.Run(string(action), func(t *testing.T) {
			ctx := t.Context()
			const literal, qualified = "./@library/file.txt", "@library/file.txt"
			f := overlayNewSQLFixture(t, map[string][]byte{qualified: []byte("base\n")})
			library := t.TempDir()
			primaryFile, libraryFile := filepath.Join(f.primary, qualified), filepath.Join(library, "file.txt")
			testutil.FailErr(t, "seed library", os.WriteFile(libraryFile, []byte("base\n"), 0644))
			id, err := f.svcs.Queue.Enqueue(ctx, api.WorkerTask{ID: "literal", ParentSessionID: f.parent, ProjectID: testdbseed.DefaultProjectID, WorkspacePath: f.primary, AgentType: "implementer", Prompt: "edit", Brief: "edit", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}})
			testutil.FailErr(t, "enqueue", err)
			branch := filepath.Join(f.dataDir, "worker-branches", id)
			testutil.FailErr(t, "make branch", os.MkdirAll(branch, 0755))
			baseline := testbaseline.Durable(t, "primary", f.sqlDB, id, f.primary)
			store := openRecoveryCheckpointStore(t)
			core, err := layeredfs.New(layeredfs.Config{ViewID: "view", BackingDir: t.TempDir(), Roots: []layeredfs.RootSpec{
				{ID: "primary", Label: "primary", TrunkPath: f.primary, IsPrimary: true}, {ID: "library", Label: "library", TrunkPath: library}}})
			testutil.FailErr(t, "open layered worker", err)
			defer func() { _ = core.ReleaseView() }()
			_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: qualified}, []byte("worker\n"), 0644)
			testutil.FailErr(t, "edit literal", err)
			_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "library", Rel: "file.txt"}, []byte("library\n"), 0644)
			testutil.FailErr(t, "edit library", err)
			pub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{Core: core, Store: store, WorkerID: id, TaskID: id, ProjectID: testdbseed.DefaultProjectID})
			testutil.FailErr(t, "make publisher", err)
			_, err = pub.Publish(ctx, checkpoint.PublishRequest{CheckpointID: "paired", Trigger: checkpoint.TriggerWorkerCompletion})
			testutil.FailErr(t, "publish", err)
			meta := workspace.JobMeta{Roots: []workspace.JobMetaRoot{{ID: "primary", Label: "primary", Path: f.primary, IsPrimary: true}, {ID: "library", Label: "library", Path: library}}, SnapshotComplete: true, LastPublishedCheckpointID: "paired", CheckpointStoreDir: store.RootDir()}
			testutil.FailErr(t, "record checkpoint", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(branch), meta))
			_, err = NewSQLStore(f.sqlDB).SetWorkerWorkspace(ctx, id, branch, baseline)
			testutil.FailErr(t, "bind worker", err)
			testutil.FailErr(t, "pending", f.svcs.Promotions.SetMergeStatus(ctx, id, api.WorkerMergeStatusPending))
			testutil.FailErr(t, "diverge primary", os.WriteFile(primaryFile, []byte("trunk\n"), 0644))
			if _, err := f.merge.PreviewForSession(ctx, f.parent, id, "summary", []string{qualified + " "}); err == nil {
				t.Fatal("selected another file after removing part of its name")
			}
			for _, selection := range [][]string{{literal}, {qualified}, {literal, qualified}, {"./@library"}, {"@library"}, nil} {
				out, err := f.merge.PreviewForSession(ctx, f.parent, id, "summary", selection)
				testutil.FailErr(t, "preview", err)
				wantLiteral, wantLibrary := selection == nil || slices.Contains(selection, literal) || slices.Contains(selection, "./@library"), selection == nil || slices.Contains(selection, qualified) || slices.Contains(selection, "@library")
				if slices.Contains(out.Paths, literal) != wantLiteral || slices.Contains(out.Paths, qualified) != wantLibrary ||
					slices.Contains(out.CleanPaths, qualified) != wantLibrary || slices.Contains(out.CleanPaths, literal) ||
					(wantLiteral && (len(out.Conflicts) != 1 || out.Conflicts[0].Path != literal)) || (!wantLiteral && len(out.Conflicts) != 0) {
					t.Errorf("selection %q reported paths %q clean %q conflicts %+v", selection, out.Paths, out.CleanPaths, out.Conflicts)
				}
			}
			assertFile := func(file, want string) {
				got, err := os.ReadFile(file)
				testutil.FailErr(t, "read project", err)
				if string(got) != want {
					t.Fatalf("%s content %q, want %q", file, got, want)
				}
			}
			if _, err := f.merge.PromoteOverlay(ctx, f.parent, id, api.PromoteOverlayInput{}); err == nil {
				t.Fatal("accepted unresolved primary conflict")
			}
			assertFile(primaryFile, "trunk\n")
			assertFile(libraryFile, "base\n")
			out, err := f.merge.PromoteOverlay(ctx, f.parent, id, api.PromoteOverlayInput{Resolutions: []api.WorkerPromoteResolution{{Path: literal, Action: action}}})
			testutil.FailErr(t, "resolve literal", err)
			if out.Status != api.WorkerMergeStatusMerged {
				t.Fatalf("status %s", out.Status)
			}
			if action == api.WorkerPromoteResolutionActionDrop {
				assertFile(primaryFile, "trunk\n")
			} else {
				assertFile(primaryFile, "worker\n")
			}
			assertFile(libraryFile, "library\n")
		})
	}
}

func TestKeepTheirsChecksTheSourceItLands(t *testing.T) {
	const original = "package app\n"
	const valid = "package app\nfunc Ready() {}\n"
	const broken = "package app\nfunc Ready( {\n"
	for _, source := range []string{"live", "sealed"} {
		cases := []string{"valid", "broken"}
		if source == "sealed" {
			cases = append(cases, "superseded")
		}
		for _, syntax := range cases {
			t.Run(source+"/"+syntax, func(t *testing.T) {
				ctx := t.Context()
				content, other := valid, broken
				if syntax == "broken" {
					content, other = broken, valid
				}
				const path = "app.go"
				const id = "claimed"
				f := overlayNewSQLFixture(t, map[string][]byte{path: []byte(original)})
				if source == "live" {
					f.seedPendingWorker(t, id, []string{path}, map[string][]byte{path: []byte(content)}, nil)
				} else {
					_, err := f.svcs.Queue.Enqueue(ctx, api.WorkerTask{ID: id, ParentSessionID: f.parent, ProjectID: testdbseed.DefaultProjectID, WorkspacePath: f.primary, AgentType: "implementer", Prompt: "edit", Brief: "edit", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}})
					testutil.FailErr(t, "enqueue", err)
					branch := filepath.Join(f.dataDir, "worker-branches", id)
					testutil.FailErr(t, "make branch", os.MkdirAll(branch, 0755))
					baseline := testbaseline.Durable(t, "primary", f.sqlDB, id, f.primary)
					store := openRecoveryCheckpointStore(t)
					core, err := layeredfs.New(layeredfs.Config{ViewID: "view", BackingDir: t.TempDir(), Roots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: f.primary, IsPrimary: true}}})
					testutil.FailErr(t, "open worker", err)
					defer func() { _ = core.ReleaseView() }()
					_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: path}, []byte(content), 0644)
					testutil.FailErr(t, "edit source", err)
					pub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{Core: core, Store: store, WorkerID: id, TaskID: id, ProjectID: testdbseed.DefaultProjectID})
					testutil.FailErr(t, "publisher", err)
					_, err = pub.Publish(ctx, checkpoint.PublishRequest{CheckpointID: "sealed", Trigger: checkpoint.TriggerWorkerCompletion})
					testutil.FailErr(t, "publish", err)
					bindRecoveryCheckpoint(t, branch, f.primary, store, "sealed")
					_, err = NewSQLStore(f.sqlDB).SetWorkerWorkspace(ctx, id, branch, baseline)
					testutil.FailErr(t, "bind worker", err)
					testutil.FailErr(t, "pending", f.svcs.Promotions.SetMergeStatus(ctx, id, api.WorkerMergeStatusPending))
					if syntax == "superseded" {
						_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: path}, []byte("package app\nfunc Later() {}\n"), 0644)
						testutil.FailErr(t, "later work", err)
						_, err = pub.Publish(ctx, checkpoint.PublishRequest{CheckpointID: "new-result", Trigger: checkpoint.TriggerWorkerCompletion})
						testutil.FailErr(t, "publish later result", err)
						f.merge.Sessions = interruptAfterWrite{MergeSessionLister: f.svcs.Queue, interrupt: func(context.Context) { bindRecoveryCheckpoint(t, branch, f.primary, store, "new-result") }}
					}
					testutil.FailErr(t, "change live file", os.WriteFile(filepath.Join(branch, path), []byte(other), 0644))
				}
				out, err := f.merge.PromoteOverlay(ctx, f.parent, id, api.PromoteOverlayInput{Resolutions: []api.WorkerPromoteResolution{{Path: path, Action: api.WorkerPromoteResolutionActionKeepTheirs}}})
				want := valid
				if syntax == "superseded" {
					want = original
					if !errors.Is(err, checkpoint.ErrStalePreviewCheckpointChanged) {
						t.Fatalf("superseded result returned %v, status %s", err, out.Status)
					}
				} else if syntax == "broken" {
					want = original
					if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.OverlayPromoteSyntaxUnhealthy {
						t.Fatalf("invalid source returned %v, status %s", err, out.Status)
					}
				} else {
					testutil.FailErr(t, "land valid source", err)
				}
				got, err := os.ReadFile(filepath.Join(f.primary, path))
				testutil.FailErr(t, "read landed file", err)
				if string(got) != want {
					t.Fatalf("landed %q, want %q", got, want)
				}
			})
		}
	}
}
