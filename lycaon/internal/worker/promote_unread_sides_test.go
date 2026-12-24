package worker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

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
	queue   *SQLQueue
	service *MergeService
}

// newSharedFileResult makes the file both sides start from with seed, changes it
// for the worker with work, and then in the project with drift.
func newSharedFileResult(t *testing.T, seed func(*testing.T, string), work func(*testing.T, *layeredfs.Core), drift func(*testing.T, string)) *sharedFileResult {
	t.Helper()
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "store.db")
	services := NewSQLServices(sqlDB, 8)
	primary := t.TempDir()
	out := &sharedFileResult{file: filepath.Join(primary, sharedFile), queue: services.Queue}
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

	store := openRecoveryCheckpointStore(t)
	publisher, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
		WorkerID: jobID, TaskID: jobID, ProjectID: testdbseed.DefaultProjectID, SourceGeneration: "gen-1", Core: core, Store: store,
	})
	testutil.FailErr(t, "open publisher", err)
	_, err = publisher.Publish(ctx, checkpoint.PublishRequest{CheckpointID: "chk", Trigger: checkpoint.TriggerWorkerCompletion})
	testutil.FailErr(t, "publish", err)
	bindRecoveryCheckpoint(t, overlay, primary, store, "chk")
	_, err = NewSQLStore(sqlDB).SetWorkerWorkspace(ctx, jobID, overlay, testbaseline.Durable(t, "root", sqlDB, jobID, primary))
	testutil.FailErr(t, "bind workspace", err)
	testutil.FailErr(t, "mark pending", services.Promotions.SetMergeStatus(ctx, jobID, api.WorkerMergeStatusPending))
	drift(t, out.file)
	out.service = &MergeService{Queue: services.Queue, Branches: services.Queue.Branches, Store: services.Promotions, DataDir: t.TempDir()}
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
			if task, ok := r.queue.Get(r.jobID); !ok || task.MergeStatus != api.WorkerMergeStatusPending {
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
