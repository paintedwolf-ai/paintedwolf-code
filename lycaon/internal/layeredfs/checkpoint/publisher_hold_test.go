package checkpoint

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Writes wait while a checkpoint reads, so it reads then only what was written since it copied the files.
// Here every stored file that was not written since is emptied at that moment, so a second look would show.
func TestTheHoldReadsOnlyFilesWrittenSinceTheyWereCopied(t *testing.T) {
	dir := t.TempDir()
	trunk, backing := filepath.Join(dir, "trunk"), filepath.Join(dir, "backing")
	for _, d := range []string{trunk, backing} {
		testutil.FailErr(t, "make folder", os.Mkdir(d, 0o755))
	}
	testutil.FailErr(t, "write project file", os.WriteFile(filepath.Join(trunk, "edited"), []byte("the project's text"), 0o600))
	core, err := layeredfs.New(layeredfs.Config{
		ViewID: "view", BackingDir: backing, Roots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: trunk, IsPrimary: true}},
	})
	testutil.FailErr(t, "open view", err)
	defer func() { _ = core.ReleaseView() }()
	at := func(rel string) layeredfs.QualifiedPath { return layeredfs.QualifiedPath{RootID: "primary", Rel: rel} }
	write := func(rel, text string) {
		t.Helper()
		_, err := core.WriteFile(at(rel), []byte(text), 0o644)
		testutil.FailErr(t, "write "+rel, err)
	}
	want := map[string]string{"edited": "the worker's text", "written": "before", "gone": "removed", "old name": "moved"}
	for i := range 50 {
		want[fmt.Sprintf("file %d", i)] = fmt.Sprintf("text %d", i)
	}
	for rel, text := range want {
		write(rel, text)
	}
	copied := map[string]bool{"the project's text": true}
	for text := range maps.Values(want) {
		copied[text] = true
	}

	store, err := NewStore(filepath.Join(dir, "store"))
	testutil.FailErr(t, "open store", err)
	atHold := func() {
		write("written", "after!")
		testutil.FailErr(t, "remove file", core.Unlink(at("gone"), false))
		testutil.FailErr(t, "rename file", core.Rename(at("old name"), at("new name")))
		want["written"], want["new name"] = "after!", want["old name"]
		delete(want, "gone")
		delete(want, "old name")
		testutil.FailErr(t, "empty the stored files", filepath.WalkDir(backing, func(name string, entry fs.DirEntry, err error) error {
			if err != nil || !entry.Type().IsRegular() {
				return err
			}
			if raw, err := os.ReadFile(name); err != nil || !copied[string(raw)] {
				return err
			}
			return os.Truncate(name, 0)
		}))
	}
	acquire := func(ctx context.Context) (layeredfs.BarrierToken, func() error, error) {
		atHold()
		if _, err := core.SnapshotJournal(); err != nil {
			return layeredfs.BarrierToken{}, nil, err
		}
		token, err := core.BeginCheckpointBarrier(ctx)
		return token, func() error { return core.EndCheckpointBarrier(token) }, err
	}
	pub, err := NewPublisher(PublisherConfig{
		Core: core, Store: store, WorkerID: "w", TaskID: "t", ProjectID: "p", Callbacks: BarrierCallbacks{AcquireAdapterBarrier: acquire},
	})
	testutil.FailErr(t, "open publisher", err)

	for _, id := range []string{"first", "nothing written since"} {
		_, err := pub.Publish(t.Context(), PublishRequest{CheckpointID: id})
		testutil.FailErr(t, "publish "+id, err)
		manifest, err := store.LoadManifest(id)
		testutil.FailErr(t, "load "+id, err)
		got := map[string]string{}
		for _, entry := range manifest.Entries {
			if entry.Deleted {
				continue
			}
			raw, err := store.ReadEntryContent(id, entry.Path)
			testutil.FailErr(t, "read "+entry.Path.Rel, err)
			got[entry.Path.Rel] = string(raw)
			if base := entry.Base.SHA256; (base != "") != (entry.Path.Rel == "edited") {
				t.Errorf("%s: %s has base %q", id, entry.Path.Rel, base)
			} else if base != "" {
				raw, err := store.ReadBlob(base)
				testutil.FailErr(t, "read base", err)
				if string(raw) != "the project's text" {
					t.Errorf("%s: base is %q", id, raw)
				}
			}
		}
		if !maps.Equal(got, want) {
			t.Errorf("%s holds %v, want %v", id, got, want)
		}
		atHold = func() {}
	}
	kept, err := os.ReadDir(store.blobsDir)
	testutil.FailErr(t, "list contents", err)
	if len(kept) != len(want)+1 {
		t.Errorf("the store keeps %d contents for %d files and one base", len(kept), len(want))
	}
}

// The changed-file limit applies only to the held list, so a worker that deletes
// temporary files before the hold is not refused when the held list fits.
func TestFileLimitIsCheckedOnTheHeldList(t *testing.T) {
	dir := t.TempDir()
	trunk, backing := filepath.Join(dir, "trunk"), filepath.Join(dir, "backing")
	for _, d := range []string{trunk, backing} {
		testutil.FailErr(t, "make folder", os.Mkdir(d, 0o755))
	}
	core, err := layeredfs.New(layeredfs.Config{
		ViewID: "view", BackingDir: backing, Roots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: trunk, IsPrimary: true}},
	})
	testutil.FailErr(t, "open view", err)
	defer func() { _ = core.ReleaseView() }()
	at := func(rel string) layeredfs.QualifiedPath { return layeredfs.QualifiedPath{RootID: "primary", Rel: rel} }
	for _, rel := range []string{"a.txt", "b.txt", "temp.txt"} {
		_, err := core.WriteFile(at(rel), []byte(rel), 0o644)
		testutil.FailErr(t, "write "+rel, err)
	}
	store, err := NewStore(filepath.Join(dir, "store"))
	testutil.FailErr(t, "open store", err)
	dropTemp := true
	acquire := func(ctx context.Context) (layeredfs.BarrierToken, func() error, error) {
		if dropTemp {
			if err := core.Unlink(at("temp.txt"), false); err != nil {
				return layeredfs.BarrierToken{}, nil, err
			}
		}
		if _, err := core.SnapshotJournal(); err != nil {
			return layeredfs.BarrierToken{}, nil, err
		}
		token, err := core.BeginCheckpointBarrier(ctx)
		return token, func() error { return core.EndCheckpointBarrier(token) }, err
	}
	pub, err := NewPublisher(PublisherConfig{
		Core: core, Store: store, WorkerID: "w", TaskID: "t", ProjectID: "p",
		MaxCheckpointFiles: 2,
		Callbacks:          BarrierCallbacks{AcquireAdapterBarrier: acquire},
	})
	testutil.FailErr(t, "open publisher", err)

	if _, err := pub.Publish(t.Context(), PublishRequest{CheckpointID: "fits-at-hold"}); err != nil {
		t.Fatalf("publish when held list fits = %v, want nil", err)
	}
	dropTemp = false
	_, err = core.WriteFile(at("c.txt"), []byte("over"), 0o644)
	testutil.FailErr(t, "write c.txt", err)
	if _, err := pub.Publish(t.Context(), PublishRequest{CheckpointID: "still-over"}); !errors.Is(err, ErrOverlayFileLimitExceeded) {
		t.Fatalf("publish when held list exceeds limit = %v, want ErrOverlayFileLimitExceeded", err)
	}
}
