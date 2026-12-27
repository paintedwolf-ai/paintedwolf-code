package workspacebaseline_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
)

func TestReplacementHidesOldDescendants(t *testing.T) {
	for _, kind := range []string{"outside", "empty", "inside", "missing", "file"} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			branch := t.TempDir()
			outside := t.TempDir()
			control := filepath.Join(outside, "nested", "value")
			writeFile(t, control, []byte("outside"), 0600)
			before, err := os.Stat(control)
			testutil.FailErr(t, "control", err)
			parent := filepath.Join(branch, "item")
			path := "item/nested/value"
			writeFile(t, filepath.Join(branch, path), []byte("baseline"), 0600)
			writeFile(t, filepath.Join(branch, "other", "nested", "value"), []byte("other"), 0600)
			storage := t.TempDir()
			blobs := sourceblob.New(filepath.Join(storage, "source-content"))
			store := workspacebaseline.New(nil, blobs, filepath.Join(storage, "manifests"))
			baseline, err := store.Capture(ctx, "worker", workspacebaseline.Branch(singleRoots(), branch))
			testutil.FailErr(t, "baseline", err)
			testutil.FailErr(t, "move original aside", os.Rename(parent, filepath.Join(t.TempDir(), "old")))
			target := outside
			switch kind {
			case "empty":
				target = t.TempDir()
			case "missing":
				target = filepath.Join(outside, "gone")
			case "inside":
				target = "other"
			case "file":
				target = ""
			}
			if target == "" {
				writeFile(t, parent, []byte("replacement"), 0644)
			} else {
				testutil.FailErr(t, "link", os.Symlink(target, parent))
			}
			reader, err := workspacebaseline.Open(ctx, baseline, blobs)
			testutil.FailErr(t, "reader", err)
			defer func() { _ = reader.Close() }()
			compare := func(dir string) []workspacebaseline.Change {
				t.Helper()
				changes, err := reader.ChangeSet(ctx, singleRoots(), dir)
				testutil.FailErr(t, "compare", err)
				if len(changes) != 2 || changes[0].Path != "item" || changes[0].Kind != workspacebaseline.ChangeCreated || changes[1].Path != path || changes[1].Kind != workspacebaseline.ChangeDeleted {
					t.Fatalf("changes: %+v", changes)
				}
				review, err := reader.ComparePath(ctx, singleRoots(), dir, path)
				testutil.FailErr(t, "review", err)
				if review.Kind != workspacebaseline.ChangeDeleted || review.Before != "baseline" || review.After != "" {
					t.Fatalf("review: %+v", review)
				}
				return changes
			}
			changes := compare(branch)
			capture, err := store.CaptureOverlay(ctx, "worker", baseline, singleRoots(), branch)
			testutil.FailErr(t, "save", err)
			if capture.Deleted != 1 {
				t.Fatalf("capture: %+v", capture)
			}
			rebuilt := t.TempDir()
			_, err = workspacebaseline.Materialize(ctx, baseline, capture.Path, blobs, singleRoots(), rebuilt, nil)
			testutil.FailErr(t, "restore", err)
			if got := compare(rebuilt); !slices.Equal(changes, got) {
				t.Errorf("rebuilt: %+v, want %+v", got, changes)
			}
			if target == "" {
				assertBody(t, filepath.Join(rebuilt, "item"), "replacement")
			} else if got, err := os.Readlink(filepath.Join(rebuilt, "item")); err != nil || got != target {
				t.Errorf("link %q, %v", got, err)
			}
			assertBody(t, filepath.Join(rebuilt, "other", "nested", "value"), "other")
			assertBody(t, control, "outside")
			after, err := os.Stat(control)
			testutil.FailErr(t, "control", err)
			if !os.SameFile(before, after) || before.Mode() != after.Mode() || !before.ModTime().Equal(after.ModTime()) {
				t.Errorf("control changed: %v -> %v", before, after)
			}
		})
	}
}

// The display-keyed format could save content from behind a replacement
// link, or omit the row entirely when its metadata matched the baseline.
func TestLegacyReplacementDoesNotRestoreHiddenBodies(t *testing.T) {
	storage := t.TempDir()
	blobs := sourceblob.New(filepath.Join(storage, "source-content"))
	store := workspacebaseline.New(nil, blobs, filepath.Join(storage, "manifests"))
	branch := t.TempDir()
	writeFile(t, filepath.Join(branch, "item", "child"), []byte("original"), 0644)
	writeFile(t, filepath.Join(branch, "retained"), []byte("retain"), 0644)
	ctx := t.Context()
	ref, err := store.Capture(ctx, "worker", workspacebaseline.Branch(singleRoots(), branch))
	testutil.FailErr(t, "capture", err)
	reader, err := workspacebaseline.Open(ctx, ref, blobs)
	testutil.FailErr(t, "reader", err)
	defer func() { _ = reader.Close() }()
	var rows []workspacebaseline.Entry
	err = reader.EachIdentity(ctx, singleRoots(), func(e workspacebaseline.Entry) error { rows = append(rows, e); return nil })
	testutil.FailErr(t, "baseline rows", err)
	baseline := filepath.Join(storage, "manifests", "old.db")
	writeLegacyManifest(t, baseline, rows)
	target := t.TempDir()
	control := filepath.Join(target, "child")
	writeFile(t, control, []byte("outside"), 0600)
	link := workspacebaseline.Entry{Path: "item", File: workspacebaseline.File{Opaque: true, Mode: uint32(os.ModeSymlink | 0777), LinkTarget: target}}
	hidden := workspacebaseline.Entry{Path: "item/child", File: rows[1].File}
	gone := workspacebaseline.Entry{Path: hidden.Path, File: workspacebaseline.File{Deleted: true}}
	for name, overlay := range map[string][]workspacebaseline.Entry{"unchanged": {link}, "added first": {hidden, link}, "added last": {link, hidden}, "deleted": {link, gone}} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "overlay.db")
			writeLegacyManifest(t, path, overlay)
			seen := map[string]workspacebaseline.OverlayChange{}
			err := workspacebaseline.EachOverlayChange(t.Context(), baseline, path, singleRoots(), func(c workspacebaseline.OverlayChange) error {
				seen[c.Rel] = c
				return nil
			})
			testutil.FailErr(t, "review", err)
			if len(seen) != 2 || !os.FileMode(seen["item"].Base.Mode).IsDir() || !seen["item/child"].Final.Deleted || seen["item/child"].Final.SHA256 != "" {
				t.Fatalf("review: %+v", seen)
			}
			out := t.TempDir()
			_, err = workspacebaseline.Materialize(t.Context(), baseline, path, blobs, singleRoots(), out, nil)
			testutil.FailErr(t, "restore", err)
			if dest, err := os.Readlink(filepath.Join(out, "item")); err != nil || dest != target {
				t.Fatalf("target %q %v", dest, err)
			}
			assertBody(t, filepath.Join(out, "retained"), "retain")
			assertBody(t, control, "outside")
		})
	}
}
