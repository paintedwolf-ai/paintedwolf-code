package worker

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func writeBranchRootsMeta(t *testing.T, branchRoot string, roots []projectroot.RootRef) {
	t.Helper()
	testutil.FailErr(t, "mkdir branch root", os.MkdirAll(branchRoot, 0o755))
	metaDir := enginepaths.MetaDirForBranchRoot(branchRoot)
	testutil.FailErr(t, "mkdir meta dir", os.MkdirAll(metaDir, 0o755))
	metaRoots := make([]workspace.JobMetaRoot, 0, len(roots))
	for _, r := range roots {
		metaRoots = append(metaRoots, workspace.JobMetaRoot{
			ID:        r.ID,
			Path:      r.Path,
			Label:     r.Label,
			IsPrimary: r.IsPrimary,
		})
	}
	testutil.FailErr(t, "write job meta", workspace.WriteJobMeta(metaDir, workspace.JobMeta{
		FormatVersion:    workspace.JobMetaFormatV1,
		Roots:            metaRoots,
		SnapshotComplete: true,
	}))
}

func TestAddMissingWorkNamesMultiRootAndRejectsUnknownFolderAsMain(t *testing.T) {
	now := time.Now().UTC()
	task := &api.WorkerTask{
		ID:        "job-1",
		Status:    api.WorkerStatusRunning,
		CreatedAt: now.Add(-time.Minute),
	}

	t.Run("multi_root_keeps_primary_bare_and_prefixes_secondary_without_collapsing", func(t *testing.T) {
		branchRoot := filepath.Join(t.TempDir(), "branch-multi")
		writeBranchRootsMeta(t, branchRoot, []projectroot.RootRef{
			{ID: "r-main", Label: "app", Path: t.TempDir(), IsPrimary: true},
			{ID: "r-lib", Label: "lib", Path: t.TempDir(), IsPrimary: false},
		})
		records := []recovery.InterruptedWorkingRecord{{
			ID:        "intr-1",
			CreatedAt: now,
			AffectedPaths: []layeredfs.QualifiedPath{
				{RootID: "r-lib", Rel: "src/a.go"},
				{RootID: "r-main", Rel: "src/a.go"},
				{RootID: "r-lib", Rel: "src/a.go"}, // duplicate in same folder
			},
		}}
		out := &api.WorkerMissingWork{}
		paths := addMissingWork(out, nil, branchRoot, task, records)
		slices.SortFunc(paths, func(a, b missingWorkPath) int {
			if a.prefix != b.prefix {
				if a.prefix < b.prefix {
					return -1
				}
				return 1
			}
			if a.rootID != b.rootID {
				if a.rootID < b.rootID {
					return -1
				}
				return 1
			}
			if a.rel < b.rel {
				return -1
			}
			if a.rel > b.rel {
				return 1
			}
			return 0
		})
		paths = slices.CompactFunc(paths, func(a, b missingWorkPath) bool {
			return a.rootID == b.rootID && a.rel == b.rel
		})
		for _, p := range paths {
			out.Paths = append(out.Paths, p.prefix+p.rel)
		}
		want := []string{"src/a.go", "@lib/src/a.go"}
		if !slices.Equal(out.Paths, want) || out.PathsUnknown {
			t.Fatalf("got paths=%v unknown=%v, want paths=%v unknown=false", out.Paths, out.PathsUnknown, want)
		}
	})

	t.Run("unreadable_layout_marks_paths_unknown_never_main", func(t *testing.T) {
		branchRoot := filepath.Join(t.TempDir(), "branch-unreadable")
		testutil.FailErr(t, "mkdir branch", os.MkdirAll(branchRoot, 0o755))
		// No job.json metadata -> LoadBranchRoots fails.
		records := []recovery.InterruptedWorkingRecord{{
			ID:        "intr-2",
			CreatedAt: now,
			AffectedPaths: []layeredfs.QualifiedPath{
				{RootID: "r-lib", Rel: "src/a.go"},
			},
		}}
		out := &api.WorkerMissingWork{}
		paths := addMissingWork(out, nil, branchRoot, task, records)
		if len(paths) != 0 || !out.PathsUnknown {
			t.Fatalf("got paths=%v unknown=%v, want empty paths and PathsUnknown=true", paths, out.PathsUnknown)
		}
	})

	t.Run("unknown_folder_id_marks_unknown_without_aliasing_main", func(t *testing.T) {
		branchRoot := filepath.Join(t.TempDir(), "branch-partial")
		writeBranchRootsMeta(t, branchRoot, []projectroot.RootRef{
			{ID: "r-main", Label: "app", Path: t.TempDir(), IsPrimary: true},
		})
		records := []recovery.InterruptedWorkingRecord{{
			ID:        "intr-3",
			CreatedAt: now,
			AffectedPaths: []layeredfs.QualifiedPath{
				{RootID: "r-main", Rel: "main.go"},
				{RootID: "r-unknown", Rel: "other.go"},
			},
		}}
		out := &api.WorkerMissingWork{}
		paths := addMissingWork(out, nil, branchRoot, task, records)
		if len(paths) != 1 || paths[0].prefix+paths[0].rel != "main.go" || !out.PathsUnknown {
			t.Fatalf("got paths=%+v unknown=%v, want only main.go and PathsUnknown=true", paths, out.PathsUnknown)
		}
	})
}
