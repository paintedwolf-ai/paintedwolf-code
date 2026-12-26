package session

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

// TestChangedPathSummaryMatchesAcrossLiveCheckpointAndSealedOverlay verifies that
// InspectOverlayChangedEntries preserves file kind and Deleted across all three
// sources (live folder, checkpoint manifest, and sealed overlay after the live
// folder is gone) so SummarizeChangedEntries produces the exact same summary.
func TestChangedPathSummaryMatchesAcrossLiveCheckpointAndSealedOverlay(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()
	branch := filepath.Join(tmp, "branch")
	if err := os.MkdirAll(branch, 0o755); err != nil {
		t.Fatalf("mkdir branch: %v", err)
	}
	writeFile := func(rel, body string) {
		t.Helper()
		p := filepath.Join(branch, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	// Base tree: one file to modify, one file to delete.
	writeFile("changed.go", "package main\n// before\n")
	writeFile("deleted.go", "package main\n// gone\n")

	roots := []projectroot.RootRef{{ID: "primary", Label: "primary", Path: branch, IsPrimary: true}}
	store := workspacebaseline.NewStore(filepath.Join(tmp, "baselines"))
	baselinePath, err := store.Capture(ctx, "job-1", roots, branch)
	if err != nil {
		t.Fatalf("Capture baseline: %v", err)
	}

	// Worker change: 1 new file in a folder, 1 modified file, 1 deleted file.
	writeFile("pkg/added.go", "package pkg\n")
	writeFile("changed.go", "package main\n// after\n")
	if err := os.Remove(filepath.Join(branch, "deleted.go")); err != nil {
		t.Fatalf("remove deleted.go: %v", err)
	}

	// 1. Live folder source (baseline-backed).
	liveTask := &api.WorkerTask{
		ID:                    "job-1",
		Status:                api.WorkerStatusComplete,
		MergeStatus:           api.WorkerMergeStatusPending,
		WorkspaceRoot:         branch,
		WorkspaceBaselinePath: baselinePath,
		Scope:                 &api.TaskScope{Mode: api.TaskScopeModeWrite},
	}
	liveEntries, err := InspectOverlayChangedEntries(ctx, liveTask, roots, "")
	if err != nil {
		t.Fatalf("InspectOverlayChangedEntries(live): %v", err)
	}
	liveSummary, err := workercompletion.SummarizeChangedEntries(liveEntries, nil)
	if err != nil {
		t.Fatalf("SummarizeChangedEntries(live): %v", err)
	}
	if liveSummary.Files != 2 || liveSummary.Deleted != 1 {
		t.Fatalf("live summary = %+v, want Files=2 Deleted=1", liveSummary)
	}

	// 2. Checkpoint manifest source for the same worker change.
	manifest := checkpoint.Manifest{
		CheckpointID: "cp-1",
		Entries: []checkpoint.ManifestEntry{
			{Path: layeredfs.QualifiedPath{RootID: "primary", Rel: "pkg/added.go"}, Kind: layeredfs.EntryRegular},
			{Path: layeredfs.QualifiedPath{RootID: "primary", Rel: "changed.go"}, Kind: layeredfs.EntryRegular},
			{Path: layeredfs.QualifiedPath{RootID: "primary", Rel: "deleted.go"}, Kind: layeredfs.EntryAbsent, Base: checkpoint.BaseEntry{Kind: layeredfs.EntryRegular}, Deleted: true},
		},
	}
	cpEntries := CheckpointManifestChangedEntries(manifest, roots)
	cpSummary, err := workercompletion.SummarizeChangedEntries(cpEntries, nil)
	if err != nil {
		t.Fatalf("SummarizeChangedEntries(checkpoint): %v", err)
	}
	if !reflect.DeepEqual(cpSummary, liveSummary) {
		t.Fatalf("checkpoint summary %+v != live summary %+v", cpSummary, liveSummary)
	}

	// 3. Sealed overlay source AFTER the live folder is gone.
	captured, err := store.CaptureOverlay(ctx, "job-1", baselinePath, roots, branch)
	if err != nil {
		t.Fatalf("CaptureOverlay: %v", err)
	}
	if err := os.RemoveAll(branch); err != nil {
		t.Fatalf("remove live folder: %v", err)
	}
	sealedTask := &api.WorkerTask{
		ID:                   "job-1",
		Status:               api.WorkerStatusComplete,
		MergeStatus:          api.WorkerMergeStatusPending,
		WorkspaceRoot:        branch,
		WorkspaceOverlayPath: captured.Path,
		Scope:                &api.TaskScope{Mode: api.TaskScopeModeWrite},
	}
	sealedEntries, err := InspectOverlayChangedEntries(ctx, sealedTask, roots, "")
	if err != nil {
		t.Fatalf("InspectOverlayChangedEntries(sealed): %v", err)
	}
	sealedSummary, err := workercompletion.SummarizeChangedEntries(sealedEntries, nil)
	if err != nil {
		t.Fatalf("SummarizeChangedEntries(sealed): %v", err)
	}
	if !reflect.DeepEqual(sealedSummary, liveSummary) {
		t.Fatalf("sealed summary %+v != live summary %+v", sealedSummary, liveSummary)
	}
	// Verify InspectOverlayChanges derives the exact same path list from entries.
	sealedPaths, err := InspectOverlayChanges(ctx, sealedTask, roots, "")
	if err != nil {
		t.Fatalf("InspectOverlayChanges(sealed): %v", err)
	}
	if len(sealedPaths) != 3 {
		t.Fatalf("InspectOverlayChanges(sealed) = %v, want 3 paths", sealedPaths)
	}

	// Verify directory entries are also preserved by kind in CheckpointManifestChangedEntries
	// and changedEntryKindFromMode.
	dirManifest := checkpoint.Manifest{
		CheckpointID: "cp-dir",
		Entries: append(manifest.Entries, checkpoint.ManifestEntry{
			Path: layeredfs.QualifiedPath{RootID: "primary", Rel: "pkg"}, Kind: layeredfs.EntryDirectory,
		}),
	}
	dirSummary, err := workercompletion.SummarizeChangedEntries(CheckpointManifestChangedEntries(dirManifest, roots), nil)
	if err != nil {
		t.Fatalf("SummarizeChangedEntries(checkpoint+dir): %v", err)
	}
	if dirSummary.Files != 2 || dirSummary.Deleted != 1 || dirSummary.Directories != 1 {
		t.Fatalf("dir summary = %+v, want Files=2 Deleted=1 Directories=1", dirSummary)
	}
}
