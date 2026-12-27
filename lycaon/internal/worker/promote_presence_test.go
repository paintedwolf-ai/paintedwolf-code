package worker

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
)

func TestAssessFileContentPresenceBeforeText(t *testing.T) {
	type outcome string
	const (
		outNoop     outcome = "noop"
		outDelete   outcome = "delete"
		outMerge    outcome = "merge"
		outConflict outcome = "conflict"
	)

	cases := []struct {
		name        string
		inBase      bool
		base        string
		baseMode    os.FileMode
		inProject   bool
		project     string
		projectMode os.FileMode
		inWorker    bool
		worker      string
		workerMode  os.FileMode
		want        outcome
		wantMerged  string
	}{
		// (false, false, false): absent everywhere
		{name: "absent_everywhere", inBase: false, inProject: false, inWorker: false, want: outNoop},

		// (false, false, true): new at worker only (empty and non-empty)
		{name: "new_worker_empty", inBase: false, inProject: false, inWorker: true, worker: "", want: outMerge, wantMerged: ""},
		{name: "new_worker_nonempty", inBase: false, inProject: false, inWorker: true, worker: "new\n", want: outMerge, wantMerged: "new\n"},

		// (false, true, false): new in project only, absent at worker (empty and non-empty)
		{name: "new_project_empty_absent_worker", inBase: false, inProject: true, project: "", inWorker: false, want: outConflict},
		{name: "new_project_nonempty_absent_worker", inBase: false, inProject: true, project: "proj\n", inWorker: false, want: outConflict},

		// (false, true, true): new on both sides (empty and non-empty)
		{name: "new_both_empty", inBase: false, inProject: true, project: "", inWorker: true, worker: "", want: outNoop},
		{name: "new_both_same", inBase: false, inProject: true, project: "same\n", inWorker: true, worker: "same\n", want: outNoop},
		{name: "new_both_project_empty_worker_filled", inBase: false, inProject: true, project: "", inWorker: true, worker: "w\n", want: outMerge, wantMerged: "w\n"},
		{name: "new_both_different", inBase: false, inProject: true, project: "p\n", inWorker: true, worker: "w\n", want: outConflict},

		// (true, false, false): deleted on both sides (empty and non-empty base)
		{name: "deleted_both_empty_base", inBase: true, base: "", inProject: false, inWorker: false, want: outNoop},
		{name: "deleted_both_nonempty_base", inBase: true, base: "old\n", inProject: false, inWorker: false, want: outNoop},

		// (true, false, true): deleted in project, present at worker
		{name: "deleted_project_worker_emptied", inBase: true, base: "old\n", inProject: false, inWorker: true, worker: "", want: outConflict},
		{name: "deleted_project_empty_base_worker_filled", inBase: true, base: "", inProject: false, inWorker: true, worker: "filled\n", want: outConflict},
		{name: "deleted_project_worker_modified", inBase: true, base: "old\n", inProject: false, inWorker: true, worker: "new\n", want: outConflict},
		{name: "deleted_project_worker_unchanged_empty", inBase: true, base: "", inProject: false, inWorker: true, worker: "", want: outNoop},
		{name: "deleted_project_worker_unchanged_nonempty", inBase: true, base: "old\n", inProject: false, inWorker: true, worker: "old\n", want: outNoop},
		{name: "deleted_project_worker_changed_only_perms", inBase: true, base: "old\n", baseMode: 0o644, inProject: false, inWorker: true, worker: "old\n", workerMode: 0o755, want: outConflict},

		// (true, true, false): present in project, deleted by worker
		{name: "deleted_worker_project_unchanged_empty", inBase: true, base: "", inProject: true, project: "", inWorker: false, want: outDelete},
		{name: "deleted_worker_project_unchanged_nonempty", inBase: true, base: "old\n", inProject: true, project: "old\n", inWorker: false, want: outDelete},
		{name: "deleted_worker_project_changed_only_perms", inBase: true, base: "old\n", baseMode: 0o644, inProject: true, project: "old\n", projectMode: 0o755, inWorker: false, want: outConflict},
		{name: "deleted_worker_project_modified_empty_base", inBase: true, base: "", inProject: true, project: "filled\n", inWorker: false, want: outConflict},
		{name: "deleted_worker_project_emptied_nonempty_base", inBase: true, base: "old\n", inProject: true, project: "", inWorker: false, want: outConflict},

		// (true, true, true): present on all sides
		{name: "present_all_same_empty", inBase: true, base: "", inProject: true, project: "", inWorker: true, worker: "", want: outNoop},
		{name: "present_all_same_nonempty", inBase: true, base: "a\n", inProject: true, project: "a\n", inWorker: true, worker: "a\n", want: outNoop},
		{name: "present_all_worker_edit", inBase: true, base: "a\n", inProject: true, project: "a\n", inWorker: true, worker: "b\n", want: outMerge, wantMerged: "b\n"},
		{name: "present_all_conflict", inBase: true, base: "a\n", inProject: true, project: "p\n", inWorker: true, worker: "w\n", want: outConflict},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			branch := t.TempDir()
			if tc.inBase {
				mode := tc.baseMode
				if mode == 0 {
					mode = 0o644
				}
				full := filepath.Join(branch, "f.txt")
				testutil.FailErr(t, "write base", os.WriteFile(full, []byte(tc.base), mode))
				testutil.FailErr(t, "chmod base", os.Chmod(full, mode))
			}
			storage := t.TempDir()
			blobs := sourceblob.New(filepath.Join(storage, "blobs"))
			store := workspacebaseline.New(nil, blobs, filepath.Join(storage, "manifests"))
			roots := []projectroot.RootRef{{ID: "root", Path: branch, IsPrimary: true}}
			baselinePath, err := store.Capture(ctx, "job", workspacebaseline.Branch(roots, branch))
			testutil.FailErr(t, "capture baseline", err)
			baseline, err := workspacebaseline.Open(ctx, baselinePath, blobs)
			testutil.FailErr(t, "open baseline", err)
			defer func() { _ = baseline.Close() }()

			var projBytes []byte
			if tc.inProject {
				projBytes = []byte(tc.project)
			}
			var workerBytes []byte
			if tc.inWorker {
				workerBytes = []byte(tc.worker)
			}
			project := promotePrimarySnapshot{exists: tc.inProject, content: projBytes, mode: tc.projectMode}
			var live *liveLanding
			if tc.workerMode != 0 {
				live = &liveLanding{worker: promotePrimarySnapshot{exists: tc.inWorker, content: workerBytes, mode: tc.workerMode}}
			}
			v := assessFileContent(ctx, "f.txt", baseline, project, live, workerBytes, tc.inWorker)

			var got outcome
			switch {
			case v.isConflict:
				got = outConflict
			case v.isDelete:
				got = outDelete
			case v.noop:
				got = outNoop
			default:
				got = outMerge
			}
			if got != tc.want {
				t.Fatalf("outcome = %s (verdict=%+v), want %s", got, v, tc.want)
			}
			if tc.want == outMerge && v.merged != tc.wantMerged {
				t.Fatalf("merged = %q, want %q", v.merged, tc.wantMerged)
			}
		})
	}
}
