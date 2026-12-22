package worker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Invariant I4: For every round of a worker with unlanded earlier results,
// the files a result records as changed are exactly those that differ from
// the previous result (read from the entries of the result's own sealed
// checkpoint, not the workspace compared with the project).
func TestI4ResultRecordsFilesChangedSincePreviousResult(t *testing.T) {
	initial := map[string][]byte{
		"a.go": []byte("package p\n\nconst A = 1\n"),
		"b.go": []byte("package p\n\nconst B = 1\n"),
	}
	f := newRetainedLaneFixture(t, initial, false)

	loadStoredResult := func(t *testing.T, jobID string) api.WorkerResult {
		t.Helper()
		var raw string
		err := f.db.QueryRowContext(t.Context(), `SELECT result_json FROM worker_results WHERE worker_job_id = ?`, jobID).Scan(&raw)
		testutil.FailErr(t, "query worker_results "+jobID, err)
		var res api.WorkerResult
		testutil.FailErr(t, "unmarshal worker_results "+jobID, json.Unmarshal([]byte(raw), &res))
		return res
	}

	assertChanged := func(t *testing.T, label string, task *api.WorkerTask, want []string) {
		t.Helper()
		if task == nil || task.Result == nil || task.Result.ChangeReport == nil {
			t.Fatalf("%s: Result.ChangeReport is nil, want changed=%v", label, want)
		}
		got := task.Result.ChangeReport.ChangedPaths
		if !slices.Equal(got, want) {
			t.Fatalf("%s: task.Result.ChangeReport.ChangedPaths = %v, want %v", label, got, want)
		}
		if task.Result.ChangeReport.WorkspaceDirty != (len(want) > 0) {
			t.Fatalf("%s: WorkspaceDirty = %v, want %v", label, task.Result.ChangeReport.WorkspaceDirty, len(want) > 0)
		}
		stored := loadStoredResult(t, task.ID)
		if stored.ChangeReport == nil || !slices.Equal(stored.ChangeReport.ChangedPaths, want) {
			t.Fatalf("%s: stored worker_results ChangeReport = %+v, want %v", label, stored.ChangeReport, want)
		}
		if helperGot := ResultChangedPaths(task.Result); !slices.Equal(helperGot, want) {
			t.Fatalf("%s: ResultChangedPaths = %v, want %v", label, helperGot, want)
		}
	}

	// Round 1: changes a.go (stays unlanded).
	r1 := f.startRound(t, "job-1", true)
	testutil.FailErr(t, "r1 write a.go", os.WriteFile(filepath.Join(r1.WorkspaceRoot, "a.go"), []byte("package p\n\nconst A = 2\n"), 0o644))
	r1Done := f.completeRound(t, r1)
	assertChanged(t, "round 1 (edit a.go)", r1Done, []string{"a.go"})

	// Round 2: changes b.go while a.go is still unlanded. Must record ONLY b.go.
	r2 := f.startRound(t, "job-2", false)
	testutil.FailErr(t, "r2 write b.go", os.WriteFile(filepath.Join(r2.WorkspaceRoot, "b.go"), []byte("package p\n\nconst B = 2\n"), 0o644))
	r2Done := f.completeRound(t, r2)
	assertChanged(t, "round 2 (edit b.go, a.go unlanded)", r2Done, []string{"b.go"})

	// Round 3: changes nothing while a.go and b.go are still unlanded. Must record nothing.
	r3 := f.startRound(t, "job-3", false)
	r3Done := f.completeRound(t, r3)
	assertChanged(t, "round 3 (no changes, a.go & b.go unlanded)", r3Done, nil)

	// Round 4: reverts a.go back to its original content while b.go stays unlanded.
	// Differs from round 3 on a.go only.
	r4 := f.startRound(t, "job-4", false)
	testutil.FailErr(t, "r4 revert a.go", os.WriteFile(filepath.Join(r4.WorkspaceRoot, "a.go"), initial["a.go"], 0o644))
	r4Done := f.completeRound(t, r4)
	assertChanged(t, "round 4 (revert a.go)", r4Done, []string{"a.go"})
}
