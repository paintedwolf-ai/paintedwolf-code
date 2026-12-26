package worker_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPromoteOverlayPreparesEveryMutationBeforeWriting(t *testing.T) {
	ctx := context.Background()
	primary := t.TempDir()
	for _, rel := range []string{"clean.go", "conflict.go"} {
		testutil.FailErr(t, "seed "+rel, os.WriteFile(filepath.Join(primary, rel), []byte("base\n"), 0o644))
	}
	scope := api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"clean.go", "conflict.go"}}
	baseline := workspaceBaselinePath(t, primary)
	testutil.FailErr(t, "diverge conflict", os.WriteFile(filepath.Join(primary, "conflict.go"), []byte("primary\n"), 0o644))

	branch := filepath.Join(primary, settingsoverlay.DirName(), "overlays", "job-atomic")
	testutil.FailErr(t, "mkdir branch", os.MkdirAll(branch, 0o755))
	testutil.FailErr(t, "write clean branch", os.WriteFile(filepath.Join(branch, "clean.go"), []byte("clean-branch\n"), 0o644))
	testutil.FailErr(t, "write conflict branch", os.WriteFile(filepath.Join(branch, "conflict.go"), []byte("conflict-branch\n"), 0o644))

	task := &api.WorkerTask{
		ID:                    "job-atomic",
		ParentSessionID:       "parent-1",
		ProjectID:             testdbseed.DefaultProjectID,
		WorkspacePath:         primary,
		WorkspaceRoot:         branch,
		WorkspaceBaselinePath: baseline,
		MergeStatus:           api.WorkerMergeStatusPending,
		Status:                api.WorkerStatusComplete,
		Scope:                 &scope,
	}
	testbaseline.RecordBranch(t, "root", task.WorkspacePath, task.WorkspaceRoot)
	svc := &worker.MergeService{
		Queue: &mergeQueueStub{task: task}, Branches: &mergeQueueStub{task: task},
		Store:   &mergeStoreStub{},
		Reject:  mergeRejectFmt(t),
		DataDir: t.TempDir(),
	}

	_, err := svc.PromoteOverlay(ctx, "parent-1", task.ID, api.PromoteOverlayInput{
		Resolutions: []api.WorkerPromoteResolution{{
			Path: "conflict.go",
			Hunks: []api.WorkerPromoteHunkResolution{{
				StartLine: 2,
				EndLine:   2,
				Content:   "invalid\n",
			}},
		}},
	})
	if err == nil {
		t.Fatal("promote accepted an invalid resolution")
	}
	assertFileContent(t, filepath.Join(primary, "clean.go"), "base\n")
	assertFileContent(t, filepath.Join(primary, "conflict.go"), "primary\n")
}

func TestPromoteOverlayRollsBackFilesystemWhenDurableCommitFails(t *testing.T) {
	primary := t.TempDir()
	testutil.FailErr(t, "seed primary", os.WriteFile(filepath.Join(primary, "main.go"), []byte("base\n"), 0o644))
	scope := api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"main.go"}}
	baseline := workspaceBaselinePath(t, primary)
	branch := filepath.Join(primary, settingsoverlay.DirName(), "overlays", "job-rollback")
	testutil.FailErr(t, "mkdir branch", os.MkdirAll(branch, 0o755))
	testutil.FailErr(t, "write branch", os.WriteFile(filepath.Join(branch, "main.go"), []byte("worker\n"), 0o644))
	task := &api.WorkerTask{
		ID: "job-rollback", ParentSessionID: "parent-1", ProjectID: testdbseed.DefaultProjectID,
		WorkspacePath: primary, WorkspaceRoot: branch, WorkspaceBaselinePath: baseline,
		MergeStatus: api.WorkerMergeStatusPending, Status: api.WorkerStatusComplete, Scope: &scope,
	}
	testbaseline.RecordBranch(t, "root", task.WorkspacePath, task.WorkspaceRoot)
	store := &mergeStoreStub{commitErr: errors.New("durable promotion rejected")}
	svc := &worker.MergeService{
		Queue: &mergeQueueStub{task: task}, Branches: &mergeQueueStub{task: task}, Store: store,
		Reject: mergeRejectFmt(t), DataDir: t.TempDir(),
	}

	out, err := svc.PromoteOverlay(t.Context(), "parent-1", task.ID, api.PromoteOverlayInput{})
	if err == nil || !strings.Contains(err.Error(), "durable promotion rejected") {
		t.Fatalf("promote error = %v", err)
	}
	if out.OverlayPromotion != nil {
		t.Fatal("rolled-back promotion emitted merged snapshots")
	}
	assertFileContent(t, filepath.Join(primary, "main.go"), "base\n")
	if !store.released || store.status != api.WorkerMergeStatusPending {
		t.Fatalf("claim cleanup = released %v status %q", store.released, store.status)
	}
}

func assertFileContent(t *testing.T, path, want string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	testutil.FailErr(t, "read "+filepath.Base(path), err)
	if string(raw) != want {
		t.Fatalf("%s = %q, want %q", filepath.Base(path), raw, want)
	}
}

func TestPromoteOverlayConflictMenuCannotLandCleanOrResolvedSubset(t *testing.T) {
	primary := t.TempDir()
	paths := []string{"clean.txt", "first.txt", "second.txt"}
	for _, path := range paths {
		testutil.FailErr(t, "seed baseline", os.WriteFile(filepath.Join(primary, path), []byte("base\n"), 0o644))
	}
	baseline := workspaceBaselinePath(t, primary)
	branch := t.TempDir()
	for _, path := range paths {
		testutil.FailErr(t, "seed worker edit", os.WriteFile(filepath.Join(branch, path), []byte("worker\n"), 0o644))
		if path != "clean.txt" {
			testutil.FailErr(t, "diverge primary", os.WriteFile(filepath.Join(primary, path), []byte("primary\n"), 0o644))
		}
	}
	task := &api.WorkerTask{
		ID: "job-conflicts", ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID,
		WorkspacePath: primary, WorkspaceRoot: branch, WorkspaceBaselinePath: baseline,
		MergeStatus: api.WorkerMergeStatusPending, Status: api.WorkerStatusComplete,
		Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: paths},
	}
	testbaseline.RecordBranch(t, "root", task.WorkspacePath, task.WorkspaceRoot)
	svc := &worker.MergeService{Queue: &mergeQueueStub{task: task}, Branches: &mergeQueueStub{task: task}, Store: &mergeStoreStub{}, Reject: mergeRejectFmt(t), DataDir: t.TempDir()}
	resolutions := []api.WorkerPromoteResolution{{Path: "first.txt", Content: "resolved\n"}, {Path: "second.txt", Content: "resolved\n"}}
	for count := 0; count < len(resolutions); count++ {
		out, err := svc.PromoteOverlay(t.Context(), "parent", task.ID, api.PromoteOverlayInput{Resolutions: resolutions[:count]})
		if err == nil {
			t.Fatal("unresolved conflicts must reject promotion")
		}
		if len(out.Conflicts) != len(resolutions)-count {
			t.Fatalf("conflict menu = %+v", out.Conflicts)
		}
		if out.Status == api.WorkerMergeStatusMerged || out.OverlayPromotion != nil {
			t.Fatal("incomplete conflict choices emitted promotion facts")
		}
		assertFileContent(t, filepath.Join(primary, "clean.txt"), "base\n")
		for _, path := range paths[1:] {
			assertFileContent(t, filepath.Join(primary, path), "primary\n")
		}
	}
	out, err := svc.PromoteOverlay(t.Context(), "parent", task.ID, api.PromoteOverlayInput{Resolutions: resolutions})
	testutil.FailErr(t, "resolve every conflict together", err)
	if out.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("promotion status = %s", out.Status)
	}
	assertFileContent(t, filepath.Join(primary, "clean.txt"), "worker\n")
	for _, path := range paths[1:] {
		assertFileContent(t, filepath.Join(primary, path), "resolved\n")
	}
}

type promotionClaimStore struct {
	*mergeStoreStub
	onClaim   func()
	onRelease func()
}

func (s *promotionClaimStore) BeginMergeApply(ctx context.Context, id string) (string, bool, error) {
	s.onClaim()
	return s.mergeStoreStub.BeginMergeApply(ctx, id)
}

func (s *promotionClaimStore) ReleaseMergeApply(ctx context.Context, id, token string) error {
	if s.onRelease != nil {
		s.onRelease()
	}
	if token != "stub-claim" || !s.claimed || s.released {
		return errors.New("invalid apply claim")
	}
	return s.mergeStoreStub.ReleaseMergeApply(ctx, id, token)
}

type promotionFolders struct {
	worker.WorkerWorkspaceManager
	released string
}

func (f *promotionFolders) DestroyWorkerWorkspace(_ context.Context, b *workspace.Binding) error {
	f.released = b.Root
	return os.Rename(b.Root, b.Root+".released")
}

func TestIncompletePromotionKeepsTheWorkerFolder(t *testing.T) {
	for _, name := range []string{"readable", "unreadable", "replaced"} {
		t.Run(name, func(t *testing.T) {
			primary := t.TempDir()
			branch := filepath.Join(t.TempDir(), "branch")
			testutil.FailErr(t, "mkdir worker", os.Mkdir(branch, 0o755))
			paths := []string{"chosen.go", "other.go"}
			for _, p := range paths {
				testutil.FailErr(t, "original file", os.WriteFile(filepath.Join(primary, p), []byte("base\n"), 0o644))
				testutil.FailErr(t, "private copy", os.WriteFile(filepath.Join(branch, p), []byte("base\n"), 0o644))
			}
			baseline := workspaceBaselinePath(t, primary)
			other := filepath.Join(branch, paths[1])
			original, err := os.Stat(filepath.Join(primary, paths[1]))
			testutil.FailErr(t, "stat original", err)
			testutil.FailErr(t, "match baseline", os.Chtimes(other, original.ModTime(), original.ModTime()))
			testutil.FailErr(t, "worker change", os.WriteFile(filepath.Join(branch, paths[0]), []byte("changed\n"), 0o644))
			task := &api.WorkerTask{ID: "job", ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID,
				WorkspacePath: primary, WorkspaceRoot: branch, WorkspaceBaselinePath: baseline,
				MergeStatus: api.WorkerMergeStatusPending, Status: api.WorkerStatusComplete,
				Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: paths}}
			testbaseline.RecordBranch(t, "root", primary, branch)
			queue := &mergeQueueStub{task: task}
			folders := &promotionFolders{}
			store := &promotionClaimStore{mergeStoreStub: &mergeStoreStub{}, onClaim: func() {
				if name == "replaced" {
					testbaseline.RecordBranch(t, "root", t.TempDir(), branch)
					return
				}
				// A second edit appears after the plan is fixed.
				testutil.FailErr(t, "second edit", os.WriteFile(other, []byte("outstanding\n"), 0o644))
				if name == "unreadable" {
					meta := enginepaths.MetaDirForBranchRoot(branch)
					testutil.FailErr(t, "hide branch topology", os.Rename(meta, meta+".hidden"))
				}
			}}
			svc := &worker.MergeService{Queue: queue, Branches: queue, Store: store, Workspace: folders, Reject: mergeRejectFmt(t), DataDir: t.TempDir()}
			out, err := svc.PromoteOverlay(t.Context(), "parent", task.ID, api.PromoteOverlayInput{})
			if err == nil || out.Status == api.WorkerMergeStatusMerged || !store.claimed || !store.released || store.status != api.WorkerMergeStatusPending || folders.released != "" {
				t.Fatalf("promotion status %q, applied %v, claim %v, released %v, stored %q, folder released %q, error %v", out.Status, out.Applied, store.claimed, store.released, store.status, folders.released, err)
			}
			for _, p := range paths {
				assertFileContent(t, filepath.Join(primary, p), "base\n")
			}
			assertFileContent(t, filepath.Join(branch, paths[0]), "changed\n")
			if name != "replaced" {
				assertFileContent(t, other, "outstanding\n")
			}
		})
	}
}

type promotionJobs struct {
	chosen, other *api.WorkerTask
	stage         string
	pending       []api.WorkerTask
	listed        func()
	afterApply    func()
}

func (j promotionJobs) Get(id string) (*api.WorkerTask, bool) {
	if id == j.other.ID {
		return j.other, true
	}
	return j.chosen, id == j.chosen.ID
}
func (j promotionJobs) EnsureWorkerBranch(ctx context.Context, id string) (*api.WorkerTask, *worker.BranchLease, worker.BranchEnsureReport, error) {
	task, _ := j.Get(id)
	return (&mergeQueueStub{task: task}).EnsureWorkerBranch(ctx, id)
}
func (j promotionJobs) OpenResults(_ context.Context, _, skip string) ([]overlayplan.LatestResult, error) {
	switch j.stage {
	case "pending":
		return nil, os.ErrPermission
	case "sibling":
		j.listed()
		var results []overlayplan.LatestResult
		for _, job := range j.pending {
			results = append(results, overlayplan.LatestResult{Handle: "r-" + job.ID, Worker: job.WorkerName, Jobs: []api.WorkerTask{job}})
		}
		return results, nil
	}
	return nil, nil
}
func (j promotionJobs) ListLiveOverlaysForSession(context.Context, string) ([]api.WorkerTask, error) {
	if j.afterApply != nil {
		j.afterApply()
	}
	if j.stage == "child" {
		return []api.WorkerTask{*j.other}, nil
	}
	return nil, nil
}

func TestPromotionPropagatesFailedListings(t *testing.T) {
	for _, stage := range []string{"plan", "empty", "pending", "sibling", "child"} {
		t.Run(stage, func(t *testing.T) {
			primary := t.TempDir()
			file := filepath.Join(primary, "edit.txt")
			testutil.FailErr(t, "create project file", os.WriteFile(file, []byte("base"), 0o644))
			makeTask := func(id string) *api.WorkerTask {
				branch := filepath.Join(t.TempDir(), "branch")
				testutil.FailErr(t, "create branch", os.Mkdir(branch, 0o755))
				baseline := map[string]testbaseline.File{"edit.txt": {Content: "base"}}
				if stage == "empty" {
					baseline = nil
				} else {
					testutil.FailErr(t, "worker edit", os.WriteFile(filepath.Join(branch, "edit.txt"), []byte(id), 0o644))
				}
				task := promoteTask(t, primary, branch, baseline, []string{"edit.txt"})
				task.ID = id
				return task
			}
			jobs := promotionJobs{chosen: makeTask("chosen"), other: makeTask("another"), stage: stage}
			jobs.other.Scope.BaseOverlayID = jobs.chosen.ID
			fail := func(task *api.WorkerTask) {
				testutil.FailErr(t, "move baseline", os.Rename(task.WorkspaceBaselinePath, task.WorkspaceBaselinePath+".held"))
			}
			if stage == "plan" {
				fail(jobs.chosen)
			}
			if stage == "child" {
				fail(jobs.other)
			}
			if stage == "sibling" {
				known := makeTask("overlap")
				jobs.other.WorkerName = "broken"
				fail(jobs.other)
				ambiguous := makeTask("space")
				ambiguous.WorkerName = "ambiguous"
				testutil.FailErr(t, "edit ambiguous path", os.WriteFile(filepath.Join(ambiguous.WorkspaceRoot, "edit.txt "), []byte("other"), 0644))
				gone := makeTask("lost")
				gone.WorkerName = "gone"
				earlier := *jobs.other
				earlier.ID = "earlier"
				unnamed := *jobs.other
				unnamed.ID = "unknown-name"
				unnamed.WorkerName = ""
				jobs.pending = []api.WorkerTask{*jobs.other, *known, *ambiguous, *gone, earlier, unnamed}
				moved := false
				jobs.listed = func() {
					if !moved {
						testutil.FailErr(t, "lose listed sibling", os.Rename(gone.WorkspaceRoot, gone.WorkspaceRoot+".held"))
						moved = true
					}
				}
			}
			store := &promotionClaimStore{mergeStoreStub: &mergeStoreStub{status: api.WorkerMergeStatusPending}, onClaim: func() {
				if stage == "empty" {
					fail(jobs.chosen)
				}
			}}
			dirs := &promotionFolders{}
			svc := &worker.MergeService{Names: mergeNamesStub{"overlap": {Handle: "r-overlap"}}, Queue: jobs, Branches: jobs, Sessions: jobs, Store: store, Workspace: dirs, Reject: mergeRejectFmt(t), DataDir: t.TempDir()}
			check := func(out api.WorkerMergeResult, err error) {
				t.Helper()
				if err != nil {
					t.Errorf("healthy worker blocked: %v", err)
					return
				}
				unknown := out.UnknownOverlap
				if unknown == nil || !slices.Equal(unknown.Workers, []string{"ambiguous", "broken", "gone"}) || unknown.UnnamedCount != 1 || !slices.Equal(out.OverlapOverlayIDs, []string{"r-overlap"}) || len(out.PathStatus) != 1 || !slices.Equal(out.PathStatus[0].OverlapOverlayIDs, out.OverlapOverlayIDs) {
					t.Errorf("unknown %+v overlaps %v statuses %+v", unknown, out.OverlapOverlayIDs, out.PathStatus)
				}
			}
			if stage == "sibling" {
				check(svc.PreviewForSession(t.Context(), jobs.chosen.ParentSessionID, jobs.chosen.ID, "summary", nil))
			}
			out, err := svc.PromoteOverlay(t.Context(), jobs.chosen.ParentSessionID, jobs.chosen.ID, api.PromoteOverlayInput{})
			if stage == "sibling" {
				check(out, err)
				assertFileContent(t, file, "chosen")
				return
			}
			wantClaim := stage == "child" || stage == "empty"
			if err == nil || store.claimed != wantClaim || store.released != wantClaim || store.status != api.WorkerMergeStatusPending || dirs.released != "" || out.OverlayPromotion != nil {
				t.Fatalf("claimed %v released %v status %s folder %q result %s error %v", store.claimed, store.released, store.status, dirs.released, out.Status, err)
			}
			assertFileContent(t, file, "base")
		})
	}
}

func TestPromotionFinishesOnlyTheClaimedWork(t *testing.T) {
	for _, action := range []string{"apply", "drop", "empty"} {
		for _, change := range []string{"replace", "delete", "mode", "add", "rollback blocked"} {
			if action == "empty" && change != "add" || action == "drop" && change == "rollback blocked" {
				continue
			}
			t.Run(action+"/"+change, func(t *testing.T) {
				primary, branch := t.TempDir(), t.TempDir()
				file := filepath.Join(primary, "edit.txt")
				chosen := filepath.Join(branch, "edit.txt")
				baseline := map[string]testbaseline.File{}
				if action != "empty" {
					baseline["edit.txt"] = testbaseline.File{Content: "base"}
					testutil.FailErr(t, "write original", os.WriteFile(file, []byte("base"), 0644))
					testutil.FailErr(t, "write proposed", os.WriteFile(chosen, []byte("chosen"), 0644))
				}
				task := promoteTask(t, primary, branch, baseline, []string{"edit.txt", "added.txt"})
				jobs := promotionJobs{chosen: task, other: &api.WorkerTask{ID: "other"}}
				store := &promotionClaimStore{mergeStoreStub: &mergeStoreStub{status: api.WorkerMergeStatusPending}}
				store.onClaim = func() {
					store.status = api.WorkerMergeStatusApplying
					switch change {
					case "replace":
						testutil.FailErr(t, "replace proposed", os.WriteFile(chosen, []byte("newest"), 0644))
					case "delete":
						testutil.FailErr(t, "delete proposed", os.Remove(chosen))
					case "mode":
						testutil.FailErr(t, "change proposed mode", os.Chmod(chosen, 0755))
					default:
						testutil.FailErr(t, "add after plan", os.WriteFile(filepath.Join(branch, "added.txt"), []byte("newest"), 0644))
					}
				}
				releases := 0
				store.onRelease = func() {
					releases++
					if action != "empty" {
						assertFileContent(t, file, "base")
					}
				}
				if change == "rollback blocked" {
					jobs.afterApply = func() {
						assertFileContent(t, file, "chosen")
						testutil.FailErr(t, "replace project during landing", os.WriteFile(file, []byte("concurrent"), 0644))
					}
				}
				dirs := &promotionFolders{}
				svc := &worker.MergeService{Queue: jobs, Branches: jobs, Sessions: jobs, Store: store, Workspace: dirs, Reject: mergeRejectFmt(t), DataDir: t.TempDir()}
				input := api.PromoteOverlayInput{}
				if action == "drop" {
					input.Resolutions = []api.WorkerPromoteResolution{{Path: "edit.txt", Action: api.WorkerPromoteResolutionActionDrop}}
				}
				out, err := svc.PromoteOverlay(t.Context(), task.ParentSessionID, task.ID, input)
				if err == nil || !store.claimed || dirs.released != "" || out.Status == api.WorkerMergeStatusMerged {
					t.Fatalf("claim %v, released %q, status %q, error %v", store.claimed, dirs.released, out.Status, err)
				}
				if change == "rollback blocked" {
					assertFileContent(t, file, "concurrent")
					if releases != 0 || store.status != api.WorkerMergeStatusApplying {
						t.Fatalf("blocked rollback, releases %d status %s", releases, store.status)
					}
					return
				}
				if releases != 1 || store.status != api.WorkerMergeStatusPending {
					t.Fatalf("releases %d status %s", releases, store.status)
				}
				if action != "empty" {
					assertFileContent(t, file, "base")
				}
				switch change {
				case "replace":
					assertFileContent(t, chosen, "newest")
				case "delete":
					if _, err := os.Lstat(chosen); !os.IsNotExist(err) {
						t.Fatalf("removed proposal stat %v", err)
					}
				case "mode":
					info, err := os.Stat(chosen)
					testutil.FailErr(t, "stat proposed file", err)
					if info.Mode().Perm() != 0755 {
						t.Fatalf("mode %v", info.Mode())
					}
				default:
					assertFileContent(t, filepath.Join(branch, "added.txt"), "newest")
				}
			})
		}
	}
}

func TestPromoteProjectEntries(t *testing.T) {
	for _, scenario := range []string{"delete empty", "both deleted", "changed drop", "changed equal", "link on claim", "replaced link", "changed write", "changed after drop"} {
		t.Run(scenario, func(t *testing.T) {
			primary, branch := t.TempDir(), t.TempDir()
			path := filepath.Join(primary, "edit.txt")
			proposed := filepath.Join(branch, "edit.txt")
			original := "base"
			if scenario == "delete empty" {
				original = ""
			}
			baseline := map[string]testbaseline.File{"edit.txt": {Content: original}}
			if scenario != "both deleted" {
				testutil.FailErr(t, "seed project", os.WriteFile(path, []byte(original), 0644))
			}
			deletion := scenario == "delete empty" || scenario == "both deleted"
			if !deletion {
				testutil.FailErr(t, "seed worker", os.WriteFile(proposed, []byte("chosen"), 0644))
			}
			if scenario == "changed equal" {
				testutil.FailErr(t, "match project", os.WriteFile(path, []byte("chosen"), 0644))
			}
			task := promoteTask(t, primary, branch, baseline, []string{"edit.txt"})
			jobs := promotionJobs{chosen: task, other: &api.WorkerTask{ID: "other"}}
			store := &promotionClaimStore{mergeStoreStub: &mergeStoreStub{status: api.WorkerMergeStatusPending}}
			store.onClaim = func() {
				store.status = api.WorkerMergeStatusApplying
				switch scenario {
				case "changed drop":
					testutil.FailErr(t, "change dropped project file", os.WriteFile(path, []byte("later"), 0644))
				case "link on claim", "replaced link":
					testutil.FailErr(t, "unlink", os.Remove(path))
					testutil.FailErr(t, "make alias", os.Symlink("second.txt", path))
				}
			}
			if scenario == "link on claim" || scenario == "replaced link" {
				testutil.FailErr(t, "seed destination", os.WriteFile(filepath.Join(primary, "second.txt"), []byte("base"), 0644))
				if scenario == "replaced link" {
					testutil.FailErr(t, "unlink", os.Remove(path))
					testutil.FailErr(t, "seed alias", os.Symlink("first.txt", path))
				}
			}
			if scenario == "changed equal" || scenario == "changed write" || scenario == "changed after drop" {
				jobs.afterApply = func() {
					if scenario != "changed after drop" {
						assertFileContent(t, path, "chosen")
					}
					testutil.FailErr(t, "replace after applying", os.WriteFile(path, []byte("later"), 0644))
				}
			}
			svc := &worker.MergeService{Queue: jobs, Branches: jobs, Sessions: jobs, Store: store, Reject: mergeRejectFmt(t), DataDir: t.TempDir()}
			in := api.PromoteOverlayInput{}
			if scenario == "changed drop" || scenario == "changed after drop" || scenario == "replaced link" {
				in.Resolutions = []api.WorkerPromoteResolution{{Path: "edit.txt", Action: api.WorkerPromoteResolutionActionDrop}}
			}
			out, err := svc.PromoteOverlay(t.Context(), task.ParentSessionID, task.ID, in)
			if deletion {
				testutil.FailErr(t, "land deletion", err)
				if _, err := os.Lstat(path); !os.IsNotExist(err) || out.Status != api.WorkerMergeStatusMerged {
					t.Fatalf("project entry %v, status %s", err, out.Status)
				}
				return
			}
			if err == nil || !store.claimed || out.Status == api.WorkerMergeStatusMerged || store.released == (scenario == "changed write") {
				t.Fatalf("status %s, claim %v, release %v, err %v", out.Status, store.claimed, store.released, err)
			}
			if scenario == "link on claim" || scenario == "replaced link" {
				if dest, err := os.Readlink(path); err != nil || dest != "second.txt" {
					t.Fatalf("project link %q, error %v", dest, err)
				}
				assertFileContent(t, filepath.Join(primary, "second.txt"), "base")
			} else {
				assertFileContent(t, path, "later")
			}
		})
	}
}
