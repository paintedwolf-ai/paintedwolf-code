package resultlanding

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// A source entry preparation left out is absent from the baseline and the branch
// alike, so promotion must not read it as something the worker deleted.
func TestEntryLeftOutOfTheBranchIsNotAWorkerDeletion(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads everything")
	}
	ctx := t.Context()
	project := t.TempDir()
	locked := filepath.Join(project, "locked.txt")
	closed := filepath.Join(project, "closed")
	inner := filepath.Join(closed, "inner.txt")
	testutil.FailErr(t, "mkdir", os.Mkdir(closed, 0o755))
	testutil.FailErr(t, "write inner", os.WriteFile(inner, []byte("inner\n"), 0o600))
	testutil.FailErr(t, "write locked", os.WriteFile(locked, []byte("locked\n"), 0o600))
	testutil.FailErr(t, "write main", os.WriteFile(filepath.Join(project, "main.go"), []byte("package main\n"), 0o644))
	testutil.FailErr(t, "lock file", os.Chmod(locked, 0))
	testutil.FailErr(t, "close directory", os.Chmod(closed, 0))
	restore := func() {
		_ = os.Chmod(closed, 0o755)
		_ = os.Chmod(locked, 0o600)
	}
	t.Cleanup(restore)

	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRootWithID(t, sqlDB, testdbseed.DefaultProjectID, "root-id", project)
	dataDir := testbaseline.DataDir(t, sqlDB)
	mgr := workspace.NewManager(filepath.Join(dataDir, "worker-branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	qServices := worker.NewSQLServices(sqlDB, 4)
	q := qServices.Queue
	q.Branches.SetBaselineStore(sourceledger.New(sqlDB, filepath.Join(dataDir, "source-content"), sourceledger.Timing{}).Baselines)
	q.Branches.SetWorkerWorkspaceManager(mgr)
	id, err := q.Enqueue(ctx, api.WorkerTask{ProjectID: testdbseed.DefaultProjectID, WorkspacePath: project, WorkspaceRootID: "root-id",
		Scope:     &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}},
		AgentType: "implementer", Prompt: "edit", Brief: "edit",
	})
	testutil.FailErr(t, "enqueue", err)
	claimed, err := q.ClaimNext(ctx, worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim", err)
	claimed, err = q.Branches.ClaimWorkerBranch(ctx, claimed.ID)
	testutil.FailErr(t, "claim branch", err)
	testutil.FailErr(t, "worker edit", os.WriteFile(filepath.Join(claimed.WorkspaceRoot, "main.go"), []byte("package worker\n"), 0o644))
	committed, err := q.Complete(ctx, claimed, api.WorkerResult{Status: "complete", Summary: "done"})
	testutil.FailErr(t, "complete", err)
	if !committed {
		t.Fatal("completion was not committed")
	}
	task, ok := qServices.Tasks.Get(id)
	if !ok {
		t.Fatal("task missing")
	}
	changed, err := session.InspectOverlayChanges(ctx, task, nil, "")
	testutil.FailErr(t, "changes", err)
	if len(changed) != 1 || changed[0] != "main.go" {
		t.Fatalf("changes = %v", changed)
	}
	svc := &MergeService{Queue: qServices.Tasks, Branches: q.Branches, Store: qServices.Promotions, Workspace: mgr, DataDir: t.TempDir()}
	out, err := svc.PromoteOverlay(ctx, "", id, api.PromoteOverlayInput{})
	testutil.FailErr(t, "promote", err)
	if out.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("promote status = %q conflicts=%+v", out.Status, out.Conflicts)
	}
	restore()
	for path, want := range map[string]string{locked: "locked\n", inner: "inner\n", filepath.Join(project, "main.go"): "package worker\n"} {
		raw, err := os.ReadFile(path)
		testutil.FailErr(t, "read after promote", err)
		if string(raw) != want {
			t.Fatalf("%s = %q, want %q", path, raw, want)
		}
	}
}

const (
	sharedFile = "shared.txt"
	// largeProjectLines of eight bytes are one more than a conflict shows.
	largeProjectLines = promoteConflictMaxFileBytes/8 + 1
)

var sharedPath = layeredfs.QualifiedPath{RootID: "primary", Rel: sharedFile}

func writeProject(t *testing.T, file, content string) {
	t.Helper()
	testutil.FailErr(t, "write project file", os.WriteFile(file, []byte(content), 0o644))
}

func workerWrites(content string) func(*testing.T, *layeredfs.Core) {
	return func(t *testing.T, core *layeredfs.Core) {
		_, err := core.WriteFile(sharedPath, []byte(content), 0o644)
		testutil.FailErr(t, "worker edit", err)
	}
}

// sharedFileResult is a worker's delivered change to one file that the project
// also changed.
type sharedFileResult struct {
	file    string
	jobID   string
	tasks   *worker.TaskReads
	service *MergeService
}

// newSharedFileResult makes the file both sides start from with seed, changes it
// for the worker with work, and then in the project with drift.
func newSharedFileResult(t *testing.T, seed func(*testing.T, string), work func(*testing.T, *layeredfs.Core), drift func(*testing.T, string)) *sharedFileResult {
	t.Helper()
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "store.db")
	services := worker.NewSQLServices(sqlDB, 8)
	primary := t.TempDir()
	out := &sharedFileResult{file: filepath.Join(primary, sharedFile), tasks: services.Tasks}
	testdbseed.InsertSessionWithRoot(t, sqlDB, "parent", testdbseed.DefaultProjectID, primary)
	seed(t, out.file)

	jobID, err := services.Queue.Enqueue(ctx, api.WorkerTask{
		ID: "job", ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: primary,
		AgentType: "implementer", Prompt: "edit", Brief: "edit", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite},
	})
	testutil.FailErr(t, "enqueue", err)
	out.jobID = jobID
	overlay := filepath.Join(testbaseline.DataDir(t, sqlDB), "worker-branches", jobID)
	testutil.FailErr(t, "create branch folder", os.MkdirAll(overlay, 0o755))
	core, err := layeredfs.New(layeredfs.Config{
		ViewID: "view", BackingDir: t.TempDir(),
		Roots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: primary, IsPrimary: true}},
	})
	testutil.FailErr(t, "open view", err)
	t.Cleanup(func() { _ = core.ReleaseView() })
	work(t, core)
	// keep_theirs takes the worker's file from its folder.
	if body, err := core.ReadFile(sharedPath); err == nil {
		testutil.FailErr(t, "write branch file", os.WriteFile(filepath.Join(overlay, sharedFile), body, 0o644))
	}

	store := openRecoveryCheckpointStore(t, services.Queue.Branches)
	publisher, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
		WorkerID: jobID, TaskID: jobID, ProjectID: testdbseed.DefaultProjectID, SourceGeneration: "gen-1", Core: core, Store: store,
	})
	testutil.FailErr(t, "open publisher", err)
	_, err = publisher.Publish(ctx, checkpoint.PublishRequest{CheckpointID: "chk", Trigger: checkpoint.TriggerWorkerCompletion})
	testutil.FailErr(t, "publish", err)
	bindRecoveryCheckpoint(t, overlay, primary, store, "chk")
	_, err = worker.NewSQLStore(sqlDB).SetWorkerWorkspace(ctx, jobID, overlay, testbaseline.Durable(t, "root", sqlDB, jobID, primary))
	testutil.FailErr(t, "bind workspace", err)
	testutil.FailErr(t, "mark pending", services.Promotions.SetMergeStatus(ctx, jobID, api.WorkerMergeStatusPending))
	drift(t, out.file)
	out.service = &MergeService{Queue: services.Tasks, Branches: services.Queue.Branches, Store: services.Promotions, DataDir: t.TempDir()}
	return out
}

// A conflict is merged by itself only when every version of the file was read as
// text. A link and a file too large to show stay a choice for the coordinator,
// and landing without that choice changes nothing.
func TestConflictWithoutEveryVersionIsNeverMergedByItself(t *testing.T) {
	for _, tc := range []struct {
		name        string
		seed, drift func(t *testing.T, file string)
		work        func(t *testing.T, core *layeredfs.Core)
	}{
		{
			name:  "project file too large to show",
			seed:  func(t *testing.T, file string) { writeProject(t, file, "base\n") },
			work:  workerWrites("worker\n"),
			drift: func(t *testing.T, file string) { writeProject(t, file, strings.Repeat("project\n", largeProjectLines)) },
		},
		{
			name: "both sides changed a link",
			seed: func(t *testing.T, file string) {
				writeProject(t, file+".base", "base\n")
				writeProject(t, file+".project", "project\n")
				testutil.FailErr(t, "seed link", os.Symlink(sharedFile+".base", file))
			},
			work: func(t *testing.T, core *layeredfs.Core) {
				testutil.FailErr(t, "worker unlink", core.Unlink(sharedPath, false))
				_, err := core.Symlink(sharedFile+".worker", sharedPath)
				testutil.FailErr(t, "worker link", err)
			},
			drift: func(t *testing.T, file string) {
				testutil.FailErr(t, "remove link", os.Remove(file))
				testutil.FailErr(t, "project link", os.Symlink(sharedFile+".project", file))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSharedFileResult(t, tc.seed, tc.work, tc.drift)
			before, err := os.Lstat(r.file)
			testutil.FailErr(t, "stat project file", err)

			preview, err := r.service.PreviewForSession(t.Context(), "parent", r.jobID, PromoteDetailFull, nil)
			testutil.FailErr(t, "preview", err)
			if len(preview.Conflicts) != 1 {
				t.Fatalf("conflicts = %+v, want one", preview.Conflicts)
			}
			if c := preview.Conflicts[0]; c.Primary != "" || c.BranchDelta != "" {
				t.Errorf("shows text that is not the project file's: %q, compared as %q", c.Primary, c.BranchDelta)
			}
			// Landing is refused until the coordinator has chosen.
			out, err := r.service.PromoteOverlay(t.Context(), "parent", r.jobID, api.PromoteOverlayInput{})
			if err == nil || len(out.Conflicts) != 1 {
				t.Errorf("landed without a choice: status %q, conflicts %+v", out.Status, out.Conflicts)
			}
			if before.Mode()&os.ModeSymlink != 0 {
				if _, err := r.service.PromoteOverlay(t.Context(), "parent", r.jobID, api.PromoteOverlayInput{
					Resolutions: []api.WorkerPromoteResolution{{Path: sharedFile, Action: api.WorkerPromoteResolutionActionKeepTheirs}},
				}); err == nil {
					t.Error("took a link's target for the file")
				}
			}
			if task, ok := r.tasks.Get(r.jobID); !ok || task.MergeStatus != api.WorkerMergeStatusPending {
				t.Errorf("result no longer waits for a choice: %+v", task)
			}
			after, err := os.Lstat(r.file)
			testutil.FailErr(t, "stat project file again", err)
			if after.Mode() != before.Mode() || after.Size() != before.Size() || !os.SameFile(before, after) {
				t.Errorf("project file was replaced: %v, was %v", after.Mode(), before.Mode())
			}
		})
	}
}

// The size a conflict can show does not limit what can land.
func TestLargeFileLands(t *testing.T) {
	line := "project\n"
	large := strings.Repeat(line, largeProjectLines)
	for _, tc := range []struct {
		name       string
		base       string
		worker     string
		resolution *api.WorkerPromoteResolution
		want       string
	}{
		{name: "worker's version", base: "base\n", worker: "worker\n", want: "worker\n",
			resolution: &api.WorkerPromoteResolution{Action: api.WorkerPromoteResolutionActionKeepTheirs}},
		{name: "project's version", base: "base\n", worker: "worker\n", want: large,
			resolution: &api.WorkerPromoteResolution{Action: api.WorkerPromoteResolutionActionKeepOurs}},
		{name: "merged content", base: "base\n", worker: "worker\n", want: "both\n",
			resolution: &api.WorkerPromoteResolution{Action: api.WorkerPromoteResolutionActionKeepBoth, Content: "both\n"}},
		{name: "merged lines", base: "base\n", worker: "worker\n", want: "worker\n" + large[len(line):],
			resolution: &api.WorkerPromoteResolution{Action: api.WorkerPromoteResolutionActionKeepBoth, Hunks: []api.WorkerPromoteHunkResolution{{StartLine: 1, EndLine: 1, Content: "worker\n"}}}},
		{name: "no conflict", base: large, worker: "worker\n" + large, want: "worker\n" + large},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSharedFileResult(t,
				func(t *testing.T, file string) { writeProject(t, file, tc.base) },
				workerWrites(tc.worker),
				func(t *testing.T, file string) { writeProject(t, file, large) })
			_, err := r.service.PreviewForSession(t.Context(), "parent", r.jobID, PromoteDetailHunks, nil)
			testutil.FailErr(t, "preview", err)
			var in api.PromoteOverlayInput
			if tc.resolution != nil {
				tc.resolution.Path = sharedFile
				in.Resolutions = []api.WorkerPromoteResolution{*tc.resolution}
			}
			out, err := r.service.PromoteOverlay(t.Context(), "parent", r.jobID, in)
			testutil.FailErr(t, "promote", err)
			got, err := os.ReadFile(r.file)
			testutil.FailErr(t, "read project file", err)
			if out.Status != api.WorkerMergeStatusMerged || string(got) != tc.want {
				t.Fatalf("status %q, landed %d bytes, want %d", out.Status, len(got), len(tc.want))
			}
		})
	}
}

// Taking the worker's version of a file it deleted deletes it.
func TestKeepingTheWorkersVersionCanDeleteTheFile(t *testing.T) {
	r := newSharedFileResult(t,
		func(t *testing.T, file string) { writeProject(t, file, "base\n") },
		func(t *testing.T, core *layeredfs.Core) {
			testutil.FailErr(t, "worker delete", core.Unlink(sharedPath, false))
		},
		func(t *testing.T, file string) { writeProject(t, file, "project\n") })
	out, err := r.service.PromoteOverlay(t.Context(), "parent", r.jobID, api.PromoteOverlayInput{
		Resolutions: []api.WorkerPromoteResolution{{Path: sharedFile, Action: api.WorkerPromoteResolutionActionKeepTheirs}},
	})
	testutil.FailErr(t, "promote", err)
	if _, err := os.Lstat(r.file); out.Status != api.WorkerMergeStatusMerged || !os.IsNotExist(err) {
		t.Fatalf("status %q, project file: %v", out.Status, err)
	}
}

// Each side that was not read or is too large is named as such, and none is shown
// as if it were an empty file.
func TestConflictMenuNamesWhatItCannotShow(t *testing.T) {
	store := openRecoveryCheckpointStore(t, worker.NewSQLServices(testdbfixture.Open(t, "store.db"), 1).Queue.Branches)
	blob := func(content string) string {
		sha, _, err := store.WriteBlobBytes([]byte(content))
		testutil.FailErr(t, "store version", err)
		return sha
	}
	lost := strings.Repeat("0", 64)
	large := strings.Repeat("x", promoteConflictMaxFileBytes+1)
	const base, project, worker = "a\nb\nc\nd\ne\n", "a\nx\nc\nd\ne\n", "a\nb\nc\ny\ne\n"
	bases := map[string]layeredfs.BaseCapture{
		"read":   {Kind: layeredfs.EntryRegular, SHA256: blob(base)},
		"absent": {Kind: layeredfs.EntryAbsent},
		"large":  {Kind: layeredfs.EntryRegular, SHA256: blob(large)},
		"unread": {Kind: layeredfs.EntryRegular, SHA256: lost},
		"none":   {},
		"link":   {Kind: layeredfs.EntrySymlink, LinkTarget: "elsewhere"},
	}
	for baseState, baseCapture := range bases {
		for _, projectState := range []string{"read", "unread", "changed", "large", "absent", "link"} {
			for _, workerState := range []string{"read", "unread", "large", "absent"} {
				conf := checkpoint.PromotionConflict{Kind: checkpoint.ConflictContentOverlap, Message: "both changed", Base: baseCapture}
				prim := promotePrimarySnapshot{content: []byte(project), exists: true}
				conf.TargetObservation.Kind, conf.TargetObservation.SHA256 = layeredfs.EntryRegular, contentSHA256([]byte(project))
				switch projectState {
				case "unread":
					prim = promotePrimarySnapshot{unread: true}
				case "changed":
					prim.content = []byte("changed since the preview\n")
				case "large":
					prim.content, conf.TargetObservation.SHA256 = []byte(large), contentSHA256([]byte(large))
				case "absent":
					prim, conf.TargetObservation.Kind = promotePrimarySnapshot{}, layeredfs.EntryAbsent
				case "link":
					conf.TargetObservation.Kind = layeredfs.EntrySymlink
				}
				switch workerState {
				case "read":
					conf.WorkerFinal.SHA256 = blob(worker)
				case "unread":
					conf.WorkerFinal.SHA256 = lost
				case "large":
					conf.WorkerFinal.SHA256 = blob(large)
				}
				got := convertCheckpointConflict(store, prim, conf, "f")
				state := baseState + " base, " + projectState + " project, " + workerState + " worker"

				unread := baseState == "unread" || projectState == "unread" || projectState == "changed" || workerState == "unread"
				if (got.Reason == api.WorkerPromoteReasonUnreadable) != unread {
					t.Errorf("%s: reason %q", state, got.Reason)
				}
				hidden := unread || baseState == "large" || projectState == "large" || workerState == "large"
				if hidden && got.Base+got.Primary+got.Branch != "" {
					t.Errorf("%s: shows text beside a version it cannot show", state)
				}
				for side, sideState := range map[string]string{"base": baseState, "project": projectState, "worker": workerState} {
					for listed, wantState := range map[string]string{"could not read: ": "unread", "too large to show: ": "large"} {
						names := slices.ContainsFunc(got.Summary, func(line string) bool {
							list, ok := strings.CutPrefix(line, listed)
							return ok && slices.Contains(strings.Split(list, ", "), side)
						})
						if names != (sideState == wantState || wantState == "unread" && sideState == "changed") {
							t.Errorf("%s: %q in %q", state, listed+side, got.Summary)
						}
					}
				}
				// The worker's change is told only against a base that is known.
				told := !hidden && workerState == "read" && (baseState == "read" || baseState == "absent")
				assessment := PromoteAssessment{Conflicts: []PromoteConflict{got}}
				for reader, delta := range map[string]string{
					"menu":          projectConflictForOutput(got, PromoteDetailFull).BaseDelta,
					"saved preview": buildPromoteSpillResult(api.WorkerMergeResult{}, assessment).Conflicts[0].BaseDelta,
					"digest":        buildConflictDigest(assessment.Conflicts)[0].BaseDelta,
				} {
					if workerState == "read" && (delta != "") != told {
						t.Errorf("%s: %s tells the worker's change as %q", state, reader, delta)
					}
				}
				// What the worker has replaces a file or fills an empty place, nothing else.
				project := projectState == "read" || projectState == "large" || projectState == "absent"
				if offered := readyResolutionForConflict(got).PathClass == "text"; offered != (project && (workerState == "read" || workerState == "large")) {
					t.Errorf("%s: offers the worker's version: %v", state, offered)
				}
			}
		}
	}
}
