package worker

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func assertRecoveredSourceConflict(t *testing.T, service *MergeService, task *api.WorkerTask, source, checkpointID, commit string) {
	t.Helper()
	_, err := service.PromoteOverlay(t.Context(), "", task.ID, api.PromoteOverlayInput{})
	var rejection *toolrejection.ToolReject
	if !errors.As(err, &rejection) || rejection.Code != policycode.OverlayPromoteConflict {
		t.Fatalf("changed source did not produce structured promotion conflict: %v", err)
	}
	assertFileHolds(t, filepath.Join(source, "main.go"), "package external\n")
	assertFileHolds(t, filepath.Join(task.WorkspaceRoot, "main.go"), "package worker\n")
	if got := strings.TrimSpace(gittest.Run(t, task.WorkspaceRoot, "rev-parse", "HEAD")); got != commit {
		t.Fatalf("rejected promotion changed worker Git history: %s", got)
	}
	retained, ok := service.Queue.Get(task.ID)
	if !ok {
		t.Fatal("rejected promotion removed worker")
	}
	store, manifest, published, err := session.OpenTaskCheckpointStore(retained, "")
	testutil.FailErr(t, "reopen rejected checkpoint", err)
	if !published || manifest.CheckpointID != checkpointID || len(manifest.Entries) != 1 {
		t.Fatalf("rejected promotion changed retained checkpoint: %+v", manifest)
	}
	base, err := store.ReadBlob(manifest.Entries[0].Base.SHA256)
	testutil.FailErr(t, "read rejected checkpoint base", err)
	if string(base) != "package main\n" {
		t.Fatalf("external source edit replaced exact base: %q", base)
	}
	// Restore only this fixture's source, then the caller retries the same checkpoint.
	testutil.FailErr(t, "resolve fixture source conflict", os.WriteFile(filepath.Join(source, "main.go"), base, 0o644))
	_, err = service.PromoteOverlay(t.Context(), "", task.ID, api.PromoteOverlayInput{})
	if !errors.Is(err, checkpoint.ErrStalePreviewTargetChanged) {
		t.Fatalf("changed target bypassed bound preview: %v", err)
	}
	assertFileHolds(t, filepath.Join(source, "main.go"), "package main\n")
	_, err = service.PreviewForSession(t.Context(), "", task.ID, "summary", nil)
	testutil.FailErr(t, "review retained checkpoint against resolved source", err)
}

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
				{RootID: "r-lib", Rel: "src/a.go"},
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
