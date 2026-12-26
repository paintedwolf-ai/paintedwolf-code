package worker

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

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

		assessment, err := AssessPromotePaths3Way(ctx, nil, task.ParentSessionID, task, []string{"big.dat"})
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
		// Both project and worker independently write identical large content.
		writeLargeFixtureFile(t, filepath.Join(primary, "big.dat"), largeSize, 'C')
		writeLargeFixtureFile(t, filepath.Join(branch, "big.dat"), largeSize, 'C')
		task := newLargePromoteTask(t, primary, branch, baselinePath)

		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)

		assessment, err := AssessPromotePaths3Way(ctx, nil, task.ParentSessionID, task, []string{"big.dat"})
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

		assessment, err := AssessPromotePaths3Way(ctx, nil, task.ParentSessionID, task, []string{"big.dat"})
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

		// Resolving with keep_theirs streams the worker's large file without loading it.
		resolutions := map[string]api.WorkerPromoteResolution{
			"big.dat": {Path: "big.dat", Action: api.WorkerPromoteResolutionActionKeepTheirs},
		}
		plans, err := preparePromoteResolutions(task, nil, []string{"big.dat"}, resolutions)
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
}
