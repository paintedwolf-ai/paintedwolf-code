package workspace_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
)

// A sealed overlay records files and links. A folder a worker made is recorded only through what it
// holds, also where the project or an older worker's result has a file, or a deletion, of its name.
func TestStackedWorkerSeesAFolderKnownOnlyFromItsFiles(t *testing.T) {
	manager, selector := fixtureMountedManager(t, nil)
	roots := singleRoot(t)
	write := func(t *testing.T, dir, rel, body string) {
		t.Helper()
		path := filepath.Join(dir, filepath.FromSlash(rel))
		testutil.FailErr(t, "make folder of "+rel, os.MkdirAll(filepath.Dir(path), 0o755))
		testutil.FailErr(t, "write "+rel, os.WriteFile(path, []byte(body), 0o644))
	}
	remove := func(t *testing.T, dir string) {
		t.Helper()
		testutil.FailErr(t, "remove file", os.Remove(filepath.Join(dir, "name")))
	}
	makeFolder := func(t *testing.T, dir string) {
		t.Helper()
		write(t, dir, "name/deep/new.txt", "new\n")
	}
	write(t, roots[0].Path, "name", "file\n")

	storage := t.TempDir()
	baselines := workspacebaseline.New(nil, sourceblob.New(filepath.Join(storage, "source-content")), filepath.Join(storage, "manifests"))
	// seal publishes what work changed in a worker's folder, which starts with or without the file.
	seal := func(t *testing.T, job, parent string, startsWithFile bool, work func(t *testing.T, dir string)) string {
		t.Helper()
		dir := t.TempDir()
		write(t, dir, "main.go", "package main\n")
		if startsWithFile {
			write(t, dir, "name", "file\n")
		}
		baseline, err := baselines.Capture(t.Context(), job, workspacebaseline.Branch(roots, dir))
		testutil.FailErr(t, "capture baseline of "+job, err)
		work(t, dir)
		overlay, err := baselines.CaptureOverlay(t.Context(), job, baseline, roots, dir)
		testutil.FailErr(t, "seal work of "+job, err)
		id, err := manager.PublishSealedOverlayCheckpoint(t.Context(), workspace.SealedOverlay{
			JobID: job, ProjectID: "project", BaselinePath: baseline, OverlayPath: overlay.Path, Roots: roots, ParentCheckpointID: parent,
		})
		testutil.FailErr(t, "publish work of "+job, err)
		return id
	}
	coord, err := manager.CheckpointCoordinator()
	testutil.FailErr(t, "open coordinator", err)

	for name, publish := range map[string]func(t *testing.T) string{
		"older worker removed the file": func(t *testing.T) string {
			return seal(t, "second", seal(t, "first", "", true, remove), false, makeFolder)
		},
		// Before folders that replace a file were recorded, the file was only deleted.
		"replaced file recorded as deleted": func(t *testing.T) string {
			manifest, err := coord.CheckpointStore().LoadManifest(seal(t, "replacing", "", true, func(t *testing.T, dir string) {
				remove(t, dir)
				makeFolder(t, dir)
			}))
			testutil.FailErr(t, "load checkpoint", err)
			manifest.CheckpointID = "sealed-earlier"
			replaced := 0
			for i, entry := range manifest.Entries {
				if entry.Path.Rel == "name" {
					entry.Deleted, entry.Kind, entry.Final = true, layeredfs.EntryAbsent, layeredfs.ChangeFinalAttr{}
					manifest.Entries[i] = entry
					replaced++
				}
			}
			if replaced != 1 {
				t.Fatalf("checkpoint has %d entries for the replaced file: %+v", replaced, manifest.Entries)
			}
			testutil.FailErr(t, "publish earlier form", coord.CheckpointStore().PublishComposedManifest(t.Context(), manifest, nil))
			return manifest.CheckpointID
		},
	} {
		t.Run(name, func(t *testing.T) {
			layers, _, err := coord.OpenCheckpointChainLayers(t.Context(), []string{publish(t)})
			testutil.FailErr(t, "open checkpoints", err)
			prepare := func(id string, adp adapter.Adapter) *adapter.PreparedView {
				view, err := adp.Prepare(t.Context(), adapter.PrepareRequest{
					ViewID: id, RuntimeDir: t.TempDir(), BackingDir: t.TempDir(), ParentLayers: layers,
					Grants: []adapter.RootGrant{{RootID: "primary", Label: "primary", SourcePath: roots[0].Path, IsPrimary: true}},
				})
				testutil.FailErr(t, "prepare "+id, err)
				t.Cleanup(func() { _, _ = adp.Release(context.Background(), id) })
				return view
			}

			core := prepare("view-mounted", selector.LinuxAdapter).Core
			for dir, child := range map[string]string{"name": "deep", "name/deep": "new.txt"} {
				listed, err := core.ReadDir(layeredfs.QualifiedPath{RootID: "primary", Rel: dir})
				if err != nil || len(listed) != 1 || listed[0].Name != child {
					t.Errorf("mounted view lists %+v in %s, %v; want %s", listed, dir, err, child)
				}
			}
			body, err := core.ReadFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "name/deep/new.txt"})
			if err != nil || string(body) != "new\n" {
				t.Errorf("mounted view reads %q, %v", body, err)
			}

			copies := adapter.NewEagerCopyAdapter()
			copied := prepare("view-copied", copies)
			body, err = os.ReadFile(filepath.Join(copied.PrimaryWorkPath, "name", "deep", "new.txt"))
			if err != nil || string(body) != "new\n" {
				t.Errorf("copied tree has %q, %v", body, err)
			}
			changed, _, err := copies.ChangedPaths(t.Context(), "view-copied")
			if err != nil || len(changed) != 0 {
				t.Errorf("untouched copy reports %v, %v", changed, err)
			}
		})
	}
}
