package worker

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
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
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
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
	qServices := NewSQLServices(sqlDB, 4)
	q := qServices.Queue
	q.Branches.SetBaselineStore(sourceledger.New(sqlDB, filepath.Join(dataDir, "source-content"), sourceledger.Timing{}).Baselines)
	q.Branches.SetWorkerWorkspaceManager(mgr)
	id, err := q.Enqueue(ctx, api.WorkerTask{ProjectID: testdbseed.DefaultProjectID, WorkspacePath: project, WorkspaceRootID: "root-id",
		Scope:     &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}},
		AgentType: "implementer", Prompt: "edit", Brief: "edit",
	})
	testutil.FailErr(t, "enqueue", err)
	claimed, err := q.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim", err)
	claimed, err = q.Branches.ClaimWorkerBranch(ctx, claimed.ID)
	testutil.FailErr(t, "claim branch", err)
	testutil.FailErr(t, "worker edit", os.WriteFile(filepath.Join(claimed.WorkspaceRoot, "main.go"), []byte("package worker\n"), 0o644))
	committed, err := q.Complete(ctx, claimed, api.WorkerResult{Status: "complete", Summary: "done"})
	testutil.FailErr(t, "complete", err)
	if !committed {
		t.Fatal("completion was not committed")
	}
	task, ok := q.reads.Get(id)
	if !ok {
		t.Fatal("task missing")
	}
	changed, err := session.InspectOverlayChanges(ctx, task, nil, "")
	testutil.FailErr(t, "changes", err)
	if len(changed) != 1 || changed[0] != "main.go" {
		t.Fatalf("changes = %v", changed)
	}
	svc := &MergeService{Queue: q.reads, Branches: q.Branches, Store: qServices.Promotions, Workspace: mgr, DataDir: t.TempDir()}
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
	tasks   *TaskReads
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
	_, err = sqlDB.ExecContext(ctx, `UPDATE worker_jobs SET status = 'complete' WHERE id = ?`, jobID)
	testutil.FailErr(t, "mark complete", err)
	testdbseed.SetWorkerMergeStatus(t, sqlDB, jobID, api.WorkerMergeStatusPending)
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
			var beforeBytes []byte
			var beforeTarget string
			if before.Mode()&os.ModeSymlink != 0 {
				beforeTarget, err = os.Readlink(r.file)
				testutil.FailErr(t, "readlink project file before", err)
			} else {
				beforeBytes, err = os.ReadFile(r.file)
				testutil.FailErr(t, "read project file before", err)
			}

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
			if task, ok := r.tasks.Get(r.jobID); !ok || task.MergeStatus != api.WorkerMergeStatusPending {
				t.Errorf("result no longer waits for a choice: %+v", task)
			}
			after, err := os.Lstat(r.file)
			testutil.FailErr(t, "stat project file again", err)
			if after.Mode() != before.Mode() || after.Size() != before.Size() || !os.SameFile(before, after) {
				t.Errorf("project file was replaced: %v, was %v", after.Mode(), before.Mode())
			}
			if before.Mode()&os.ModeSymlink != 0 {
				afterTarget, err := os.Readlink(r.file)
				testutil.FailErr(t, "readlink project file after", err)
				if afterTarget != beforeTarget {
					t.Errorf("symlink target changed: %q, was %q", afterTarget, beforeTarget)
				}
			} else {
				afterBytes, err := os.ReadFile(r.file)
				testutil.FailErr(t, "read project file after", err)
				if string(afterBytes) != string(beforeBytes) {
					t.Errorf("project file bytes changed after refused promotion")
				}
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
		wantRefuse bool
	}{
		{name: "worker's version", base: "base\n", worker: "worker\n", want: "worker\n",
			resolution: &api.WorkerPromoteResolution{Action: api.WorkerPromoteResolutionActionKeepTheirs}},
		{name: "project's version", base: "base\n", worker: "worker\n", want: large,
			resolution: &api.WorkerPromoteResolution{Action: api.WorkerPromoteResolutionActionKeepOurs}},
		{name: "merged content refused above text limit", base: "base\n", worker: "worker\n", want: large, wantRefuse: true,
			resolution: &api.WorkerPromoteResolution{Action: api.WorkerPromoteResolutionActionKeepBoth, Content: "both\n"}},
		{name: "merged lines refused above text limit", base: "base\n", worker: "worker\n", want: large, wantRefuse: true,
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
			if tc.wantRefuse {
				if err == nil {
					t.Fatalf("expected refusal above text limit, got status %q", out.Status)
				}
				got, rErr := os.ReadFile(r.file)
				testutil.FailErr(t, "read project file", rErr)
				if string(got) != tc.want {
					t.Fatalf("refused resolution mutated project file: got %d bytes, want %d", len(got), len(tc.want))
				}
				return
			}
			testutil.FailErr(t, "promote", err)
			got, err := os.ReadFile(r.file)
			testutil.FailErr(t, "read project file", err)
			if out.Status != api.WorkerMergeStatusMerged || string(got) != tc.want {
				t.Fatalf("status %q, landed %d bytes, want %d", out.Status, len(got), len(tc.want))
			}
		})
	}
}

func writeLargeFixtureFile(t *testing.T, path string, totalBytes int64, fill byte) string {
	t.Helper()
	f, err := os.Create(path)
	testutil.FailErr(t, "create large file", err)
	defer func() { _ = f.Close() }()
	chunk := make([]byte, 64*1024)
	for i := range chunk {
		chunk[i] = fill
	}
	h := sha256.New()
	w := io.MultiWriter(f, h)
	remaining := totalBytes
	for remaining > 0 {
		n := int64(len(chunk))
		if remaining < n {
			n = remaining
		}
		_, err := w.Write(chunk[:n])
		testutil.FailErr(t, "write large chunk", err)
		remaining -= n
	}
	testutil.FailErr(t, "close large file", f.Close())
	return hex.EncodeToString(h.Sum(nil))
}

func digestLargeFixtureFile(t *testing.T, path string) (string, int64) {
	t.Helper()
	f, err := os.Open(path)
	testutil.FailErr(t, "open large file", err)
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, f)
	testutil.FailErr(t, "hash large file", err)
	return hex.EncodeToString(h.Sum(nil)), n
}

func newLargePromoteTask(t *testing.T, primary, branch, baselinePath string) *api.WorkerTask {
	t.Helper()
	testbaseline.RecordBranch(t, "root", primary, branch)
	return &api.WorkerTask{
		ID:                    "job-large",
		ParentSessionID:       "sess-large",
		ProjectID:             testdbseed.DefaultProjectID,
		WorkspacePath:         primary,
		WorkspaceRoot:         branch,
		MergeStatus:           api.WorkerMergeStatusPending,
		Scope:                 &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"big.dat"}},
		WorkspaceBaselinePath: baselinePath,
		Status:                api.WorkerStatusComplete,
	}
}

func TestPromoteLargeFileAllCasesWithBoundedMemory(t *testing.T) {
	// Well above promoteConflictMaxFileBytes (2 MiB).
	const largeSize = 5 * promoteConflictMaxFileBytes

	t.Run("unchanged in project lands cleanly and rolls back from disk", func(t *testing.T) {
		ctx := t.Context()
		primary := t.TempDir()
		branch := t.TempDir()
		primaryFile := filepath.Join(primary, "big.dat")
		branchFile := filepath.Join(branch, "big.dat")

		baseSHA := writeLargeFixtureFile(t, primaryFile, largeSize, 'A')
		baselinePath := testbaseline.Capture(t, "root", primary)
		workerSHA := writeLargeFixtureFile(t, branchFile, largeSize, 'B')
		task := newLargePromoteTask(t, primary, branch, baselinePath)

		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)

		assessment, err := AssessPromotePaths3Way(ctx, nil, ChatResults{SessionID: task.ParentSessionID}, task, []string{"big.dat"})
		testutil.FailErr(t, "AssessPromotePaths3Way", err)
		if len(assessment.Conflicts) != 0 {
			t.Fatalf("conflicts = %+v, want none", assessment.Conflicts)
		}
		if len(assessment.CleanPaths) != 1 || assessment.CleanPaths[0] != "big.dat" {
			t.Fatalf("clean = %v, want [big.dat]", assessment.CleanPaths)
		}
		if len(assessment.MergeResults) != 1 || assessment.MergeResults[0].SourcePath == "" || assessment.MergeResults[0].Content != "" {
			t.Fatalf("merge results = %+v, want streamed SourcePath with empty Content", assessment.MergeResults)
		}

		plans, err := prepareMergeMutations(assessment)
		testutil.FailErr(t, "prepareMergeMutations", err)
		if issue := validatePromoteSyntax(ctx, plans, nil); issue != nil {
			t.Fatalf("validatePromoteSyntax = %+v, want nil", issue)
		}

		tx, err := beginPromoteTransaction(t.TempDir(), task.ID, plans)
		testutil.FailErr(t, "beginPromoteTransaction", err)
		promote := PromoteRootsForTask(task, nil)
		testutil.FailErr(t, "apply", tx.apply(ctx, promote, task))

		gotSHA, gotSize := digestLargeFixtureFile(t, primaryFile)
		if gotSize != largeSize || gotSHA != workerSHA {
			t.Fatalf("landed file size=%d sha=%s, want size=%d sha=%s", gotSize, gotSHA, largeSize, workerSHA)
		}

		testutil.FailErr(t, "rollback", tx.rollback(ctx))

		runtime.ReadMemStats(&after)
		allocDelta := after.TotalAlloc - before.TotalAlloc
		if allocDelta >= largeSize/2 {
			t.Fatalf("large-file assess+promote+rollback allocated %d bytes for %d-byte file; expected bounded memory", allocDelta, largeSize)
		}

		restoredSHA, restoredSize := digestLargeFixtureFile(t, primaryFile)
		if restoredSize != largeSize || restoredSHA != baseSHA {
			t.Fatalf("restored file size=%d sha=%s, want size=%d sha=%s", restoredSize, restoredSHA, largeSize, baseSHA)
		}
	})

	t.Run("identical on both sides is a clean no-op", func(t *testing.T) {
		ctx := t.Context()
		primary := t.TempDir()
		branch := t.TempDir()
		writeLargeFixtureFile(t, filepath.Join(primary, "big.dat"), largeSize, 'A')
		baselinePath := testbaseline.Capture(t, "root", primary)
		writeLargeFixtureFile(t, filepath.Join(primary, "big.dat"), largeSize, 'C')
		writeLargeFixtureFile(t, filepath.Join(branch, "big.dat"), largeSize, 'C')
		task := newLargePromoteTask(t, primary, branch, baselinePath)

		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)

		assessment, err := AssessPromotePaths3Way(ctx, nil, ChatResults{SessionID: task.ParentSessionID}, task, []string{"big.dat"})
		testutil.FailErr(t, "AssessPromotePaths3Way", err)

		runtime.ReadMemStats(&after)
		if allocDelta := after.TotalAlloc - before.TotalAlloc; allocDelta >= largeSize/2 {
			t.Fatalf("no-op assessment allocated %d bytes for %d-byte file; expected bounded memory", allocDelta, largeSize)
		}
		if len(assessment.Conflicts) != 0 {
			t.Fatalf("conflicts = %+v, want none", assessment.Conflicts)
		}
		if len(assessment.CleanPaths) != 1 || assessment.CleanPaths[0] != "big.dat" {
			t.Fatalf("clean = %v, want [big.dat]", assessment.CleanPaths)
		}
		if len(assessment.MergeResults) != 0 {
			t.Fatalf("merge results = %+v, want none for no-op", assessment.MergeResults)
		}
	})

	t.Run("changed on both sides conflicts without text and keep_theirs streams", func(t *testing.T) {
		ctx := t.Context()
		primary := t.TempDir()
		branch := t.TempDir()
		primaryFile := filepath.Join(primary, "big.dat")
		branchFile := filepath.Join(branch, "big.dat")

		writeLargeFixtureFile(t, primaryFile, largeSize, 'A')
		baselinePath := testbaseline.Capture(t, "root", primary)
		writeLargeFixtureFile(t, primaryFile, largeSize, 'P')
		workerSHA := writeLargeFixtureFile(t, branchFile, largeSize, 'W')
		task := newLargePromoteTask(t, primary, branch, baselinePath)

		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)

		assessment, err := AssessPromotePaths3Way(ctx, nil, ChatResults{SessionID: task.ParentSessionID}, task, []string{"big.dat"})
		testutil.FailErr(t, "AssessPromotePaths3Way", err)
		if len(assessment.Conflicts) != 1 {
			t.Fatalf("conflicts = %d, want 1", len(assessment.Conflicts))
		}
		c := assessment.Conflicts[0]
		if c.Reason != api.WorkerPromoteReasonThreeWayUnresolved {
			t.Fatalf("conflict reason = %q, want %q", c.Reason, api.WorkerPromoteReasonThreeWayUnresolved)
		}
		if c.Base != "" || c.Primary != "" || c.Branch != "" {
			t.Fatalf("conflict carried file text (base=%d primary=%d branch=%d), want none", len(c.Base), len(c.Primary), len(c.Branch))
		}

		resolutions := map[string]api.WorkerPromoteResolution{
			"big.dat": {Path: "big.dat", Action: api.WorkerPromoteResolutionActionKeepTheirs},
		}
		plans, err := preparePromoteResolutions(ctx, promoteWork{task: task, shownFiles: assessment.shownFiles()}, []string{"big.dat"}, resolutions)
		testutil.FailErr(t, "preparePromoteResolutions", err)
		if len(plans) != 1 || plans[0].targetSourcePath == "" || len(plans[0].target) != 0 {
			t.Fatalf("resolution plan = %+v, want streamed targetSourcePath", plans)
		}
		tx, err := beginPromoteTransaction(t.TempDir(), task.ID, plans)
		testutil.FailErr(t, "beginPromoteTransaction", err)
		promote := PromoteRootsForTask(task, nil)
		testutil.FailErr(t, "apply keep_theirs", tx.apply(ctx, promote, task))
		testutil.FailErr(t, "close", tx.close())

		runtime.ReadMemStats(&after)
		if allocDelta := after.TotalAlloc - before.TotalAlloc; allocDelta >= largeSize/2 {
			t.Fatalf("conflict+keep_theirs allocated %d bytes for %d-byte file; expected bounded memory", allocDelta, largeSize)
		}

		gotSHA, gotSize := digestLargeFixtureFile(t, primaryFile)
		if gotSize != largeSize || gotSHA != workerSHA {
			t.Fatalf("landed file size=%d sha=%s, want size=%d sha=%s", gotSize, gotSHA, largeSize, workerSHA)
		}
	})

	t.Run("keep_both content and hunks succeed just below limit and refuse above with bounded memory", func(t *testing.T) {
		ctx := t.Context()
		belowLines := "project\n" + strings.Repeat("z", promoteConflictMaxFileBytes-10) + "\n"
		for _, mode := range []string{"content", "hunks"} {
			t.Run("below_"+mode, func(t *testing.T) {
				primary := t.TempDir()
				branch := t.TempDir()
				primaryFile := filepath.Join(primary, "big.dat")
				testutil.FailErr(t, "write primary", os.WriteFile(primaryFile, []byte("base\n"+belowLines[len("project\n"):]), 0o644))
				baselinePath := testbaseline.Capture(t, "root", primary)
				testutil.FailErr(t, "change project", os.WriteFile(primaryFile, []byte(belowLines), 0o644))
				testutil.FailErr(t, "write branch", os.WriteFile(filepath.Join(branch, "big.dat"), []byte("worker\n"+belowLines[len("project\n"):]), 0o644))
				task := newLargePromoteTask(t, primary, branch, baselinePath)

				res := api.WorkerPromoteResolution{Path: "big.dat", Action: api.WorkerPromoteResolutionActionKeepBoth}
				want := "merged-below\n"
				if mode == "content" {
					res.Content = want
				} else {
					res.Hunks = []api.WorkerPromoteHunkResolution{{StartLine: 1, EndLine: 1, Content: "edited\n"}}
					want = "edited\n" + belowLines[len("project\n"):]
				}
				assessment, err := AssessPromotePaths3Way(ctx, nil, ChatResults{SessionID: task.ParentSessionID}, task, []string{"big.dat"})
				testutil.FailErr(t, "assess conflict", err)
				plans, err := preparePromoteResolutions(ctx, promoteWork{task: task, shownFiles: assessment.shownFiles()}, []string{"big.dat"}, map[string]api.WorkerPromoteResolution{"big.dat": res})
				testutil.FailErr(t, "preparePromoteResolutions below", err)
				tx, err := beginPromoteTransaction(t.TempDir(), task.ID, plans)
				testutil.FailErr(t, "beginPromoteTransaction", err)
				testutil.FailErr(t, "apply", tx.apply(ctx, PromoteRootsForTask(task, nil), task))
				testutil.FailErr(t, "close", tx.close())
				got, err := os.ReadFile(primaryFile)
				testutil.FailErr(t, "read landed", err)
				if string(got) != want {
					t.Fatalf("landed len=%d, want %d", len(got), len(want))
				}
			})

			t.Run("above_"+mode, func(t *testing.T) {
				primary := t.TempDir()
				branch := t.TempDir()
				primaryFile := filepath.Join(primary, "big.dat")
				origSHA := writeLargeFixtureFile(t, primaryFile, largeSize, 'P')
				baselinePath := testbaseline.Capture(t, "root", primary)
				writeLargeFixtureFile(t, filepath.Join(branch, "big.dat"), largeSize, 'W')
				task := newLargePromoteTask(t, primary, branch, baselinePath)

				res := api.WorkerPromoteResolution{Path: "big.dat", Action: api.WorkerPromoteResolutionActionKeepBoth}
				if mode == "content" {
					res.Content = "short\n"
				} else {
					res.Hunks = []api.WorkerPromoteHunkResolution{{StartLine: 1, EndLine: 1, Content: "edited\n"}}
				}

				runtime.GC()
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				_, err := preparePromoteResolutions(ctx, promoteWork{task: task}, []string{"big.dat"}, map[string]api.WorkerPromoteResolution{"big.dat": res})
				runtime.ReadMemStats(&after)
				if !errors.Is(err, textfile.ErrRawTooLarge) {
					t.Fatalf("above limit (%s) = %v, want oversized refusal", mode, err)
				}
				if allocDelta := after.TotalAlloc - before.TotalAlloc; allocDelta >= largeSize/2 {
					t.Fatalf("refused %s allocated %d bytes for %d-byte file", mode, allocDelta, largeSize)
				}
				gotSHA, gotSize := digestLargeFixtureFile(t, primaryFile)
				if gotSize != largeSize || gotSHA != origSHA {
					t.Fatalf("project file changed after refusal: size=%d sha=%s", gotSize, gotSHA)
				}
			})
		}
	})
}

func TestAuthoredResolutionCarriesOmittedBeforeMetadataAndReasksOnChange(t *testing.T) {
	project := t.TempDir()
	work := promoteWork{task: &api.WorkerTask{WorkspacePath: project}}
	const largeSize int64 = 2 << 20
	const shaA = "1111111111111111111111111111111111111111111111111111111111111111"
	const shaB = "2222222222222222222222222222222222222222222222222222222222222222"

	planA := promoteMutation{
		path:           "big.dat",
		original:       nil,
		originalSize:   largeSize,
		originalSHA256: shaA,
		originalExists: true,
		target:         []byte("merged\n"),
		authored:       true,
	}
	authoredA, err := authoredResolutions(work, []promoteMutation{planA})
	testutil.FailErr(t, "authoredResolutions A", err)
	if len(authoredA) != 1 {
		t.Fatalf("len(authoredA) = %d, want 1", len(authoredA))
	}
	changeA := authoredResolutionChange(tools.ToolContext{}, authoredA[0])
	if changeA.Preview.BeforeBytes != largeSize || changeA.Preview.BeforeSHA256 != shaA {
		t.Fatalf("preview before = (%d, %q), want (%d, %q)", changeA.Preview.BeforeBytes, changeA.Preview.BeforeSHA256, largeSize, shaA)
	}
	if changeA.Preview.Before != "" || changeA.Preview.PreviewNote == "" {
		t.Fatalf("preview text/note = (%q, %q), want empty text and non-empty note", changeA.Preview.Before, changeA.Preview.PreviewNote)
	}

	planB := planA
	planB.originalSHA256 = shaB
	authoredB, err := authoredResolutions(work, []promoteMutation{planB})
	testutil.FailErr(t, "authoredResolutions B", err)
	if reflect.DeepEqual(authoredA, authoredB) {
		t.Fatal("authored resolutions matched after original digest changed with unloaded text")
	}
}

func TestPromoteThreeWayOriginalAboveAndBelowLimit(t *testing.T) {
	ctx := t.Context()
	for _, orig := range []struct {
		name  string
		large bool
	}{
		{name: "below limit", large: false},
		{name: "above limit", large: true},
	} {
		t.Run(orig.name, func(t *testing.T) {
			setup := func(t *testing.T) (*PromoteResult, *workspacebaseline.Reader, string, string) {
				t.Helper()
				primary := t.TempDir()
				branch := t.TempDir()
				primaryFile := filepath.Join(primary, "doc.txt")
				branchFile := filepath.Join(branch, "doc.txt")
				if orig.large {
					writeLargeFixtureFile(t, primaryFile, promoteConflictMaxFileBytes+64*1024, 'A')
					writeLargeFixtureFile(t, branchFile, promoteConflictMaxFileBytes+64*1024, 'A')
				} else {
					testutil.FailErr(t, "write primary base", os.WriteFile(primaryFile, []byte("base\n"), 0o644))
					testutil.FailErr(t, "write branch base", os.WriteFile(branchFile, []byte("base\n"), 0o644))
				}
				baselinePath := testbaseline.Capture(t, "root", primary)
				reader, err := workspacebaseline.Open(ctx, baselinePath, workspacebaseline.ContentStore(baselinePath))
				testutil.FailErr(t, "open baseline", err)
				t.Cleanup(func() { _ = reader.Close() })
				task := newLargePromoteTask(t, primary, branch, baselinePath)
				promote, err := OpenPromoteResult(ctx, task, nil)
				testutil.FailErr(t, "open worker result", err)
				return promote, reader, primaryFile, branchFile
			}

			t.Run("both equal", func(t *testing.T) {
				promote, reader, primaryFile, branchFile := setup(t)
				testutil.FailErr(t, "write primary", os.WriteFile(primaryFile, []byte("same\n"), 0o644))
				testutil.FailErr(t, "write branch", os.WriteFile(branchFile, []byte("same\n"), 0o644))
				v := assessPromotePath3Way(ctx, promote, "doc.txt", reader)
				if v.isConflict || !v.noop {
					t.Fatalf("both equal = %+v, want noop without conflict", v)
				}
			})

			t.Run("both different", func(t *testing.T) {
				promote, reader, primaryFile, branchFile := setup(t)
				testutil.FailErr(t, "write primary", os.WriteFile(primaryFile, []byte("ours\n"), 0o644))
				testutil.FailErr(t, "write branch", os.WriteFile(branchFile, []byte("theirs\n"), 0o644))
				v := assessPromotePath3Way(ctx, promote, "doc.txt", reader)
				if !v.isConflict || v.conflict.Reason != api.WorkerPromoteReasonThreeWayUnresolved {
					t.Fatalf("both different = %+v, want three-way unresolved conflict", v)
				}
				if v.conflict.Primary != "ours\n" || v.conflict.Branch != "theirs\n" {
					t.Fatalf("conflict texts = primary:%q branch:%q", v.conflict.Primary, v.conflict.Branch)
				}
				if orig.large && v.conflict.Base != "" {
					t.Fatalf("above-limit original text should be omitted, got %q", v.conflict.Base)
				}
				res := api.WorkerPromoteResolution{Path: "doc.txt", Action: api.WorkerPromoteResolutionActionKeepBoth, Content: "custom\n"}
				plans, err := preparePromoteResolutions(ctx, promoteWork{task: promote.task}, []string{"doc.txt"}, map[string]api.WorkerPromoteResolution{"doc.txt": res})
				testutil.FailErr(t, "keep_both after shrink", err)
				if len(plans) != 1 || string(plans[0].target) != "custom\n" {
					t.Fatalf("keep_both plans = %+v", plans)
				}
			})

			t.Run("only worker changed", func(t *testing.T) {
				promote, reader, _, branchFile := setup(t)
				testutil.FailErr(t, "write branch", os.WriteFile(branchFile, []byte("theirs\n"), 0o644))
				v := assessPromotePath3Way(ctx, promote, "doc.txt", reader)
				if v.isConflict || v.noop || v.isDelete {
					t.Fatalf("only worker changed = %+v, want clean land", v)
				}
				if !orig.large && v.merged != "theirs\n" {
					t.Fatalf("merged = %q, want theirs", v.merged)
				}
				if orig.large && v.sourcePath != branchFile {
					t.Fatalf("sourcePath = %q, want %q", v.sourcePath, branchFile)
				}
			})

			t.Run("only project changed", func(t *testing.T) {
				promote, reader, primaryFile, _ := setup(t)
				testutil.FailErr(t, "write primary", os.WriteFile(primaryFile, []byte("ours\n"), 0o644))
				v := assessPromotePath3Way(ctx, promote, "doc.txt", reader)
				if v.isConflict || v.isDelete {
					t.Fatalf("only project changed = %+v, want no conflict", v)
				}
				if orig.large && !v.noop {
					t.Fatalf("large only project changed = %+v, want noop", v)
				}
				if !orig.large && !v.noop && v.merged != "ours\n" {
					t.Fatalf("small only project changed = %+v, want ours or noop", v)
				}
			})

			t.Run("worker removed, project unchanged", func(t *testing.T) {
				promote, reader, _, branchFile := setup(t)
				testutil.FailErr(t, "remove branch", os.Remove(branchFile))
				v := assessPromotePath3Way(ctx, promote, "doc.txt", reader)
				if v.isConflict || !v.isDelete {
					t.Fatalf("worker removed, project unchanged = %+v, want delete", v)
				}
			})

			t.Run("worker removed, project changed", func(t *testing.T) {
				promote, reader, primaryFile, branchFile := setup(t)
				testutil.FailErr(t, "write primary", os.WriteFile(primaryFile, []byte("ours\n"), 0o644))
				testutil.FailErr(t, "remove branch", os.Remove(branchFile))
				v := assessPromotePath3Way(ctx, promote, "doc.txt", reader)
				if !v.isConflict || v.conflict.Reason != api.WorkerPromoteReasonBranchMissing {
					t.Fatalf("worker removed, project changed = %+v, want branch missing conflict", v)
				}
				if v.conflict.Primary != "ours\n" {
					t.Fatalf("conflict primary = %q, want ours", v.conflict.Primary)
				}
				if orig.large && v.conflict.Base != "" {
					t.Fatalf("above-limit original text should be omitted, got %q", v.conflict.Base)
				}
			})
		})
	}
}

func TestLandingRejectsChangedLargeFilesAndUnrootedParents(t *testing.T) {
	primary, branch := t.TempDir(), t.TempDir()
	const size = promoteConflictMaxFileBytes + 1
	projectFile, workerFile := filepath.Join(primary, "big.dat"), filepath.Join(branch, "big.dat")
	original := writeLargeFixtureFile(t, projectFile, size, 'A')
	baseline := testbaseline.Capture(t, "root", primary)
	writeLargeFixtureFile(t, workerFile, size, 'W')
	task := newLargePromoteTask(t, primary, branch, baseline)
	result, err := OpenPromoteResult(t.Context(), task, nil)
	testutil.FailErr(t, "open branch", err)
	for _, side := range []string{"project", "worker"} {
		if side == "worker" {
			testutil.FailErr(t, "small project", os.WriteFile(projectFile, []byte("small"), 0o600))
		}
		if a, b, _, err := result.ReadPairBytes(t.Context(), "big.dat"); !errors.Is(err, textfile.ErrRawTooLarge) || a != nil || b != nil {
			t.Fatalf("oversized %s pair returned lengths %d,%d and %v", side, len(a), len(b), err)
		}
	}
	writeLargeFixtureFile(t, projectFile, size, 'A')
	assessment, err := AssessPromotePaths3Way(t.Context(), nil, ChatResults{SessionID: task.ParentSessionID}, task, []string{"big.dat"})
	testutil.FailErr(t, "assess", err)
	plans, err := prepareMergeMutations(assessment)
	testutil.FailErr(t, "prepare", err)
	writeLargeFixtureFile(t, workerFile, size, 'X')
	if err := verifyPromoteOriginals(t.Context(), result.PromoteRoots, task, plans); err == nil {
		t.Fatal("changed worker was accepted")
	}
	if got, _ := digestLargeFixtureFile(t, projectFile); got != original {
		t.Fatal("project file changed")
	}
	outside := t.TempDir()
	testutil.FailErr(t, "link parent", os.Symlink(outside, filepath.Join(primary, "link")))
	if err := result.writePrimaryBytes(task, "link/new/file", []byte("x"), nil, nil); err == nil {
		t.Fatal("recovery through link succeeded")
	}
	if _, err := os.Stat(filepath.Join(outside, "new")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected directory outside project: %v", err)
	}
}
