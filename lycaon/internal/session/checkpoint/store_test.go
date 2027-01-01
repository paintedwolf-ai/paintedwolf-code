package checkpoint

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/checkpointrefs"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/sourcerewind"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/zstdcodec"
)

func newTestCheckpointStore(t *testing.T) (*Store, string) {
	t.Helper()
	dir := t.TempDir()
	sessions := storetest.New(t)
	testdbseed.InsertSessionWithRoot(t, sessions.DB(), "session", testdbseed.DefaultProjectID, dir)
	store := New(t.TempDir(), dir, sessions.Checkpoints)
	if store == nil {
		t.Fatal("NewCheckpointStore returned nil for a real state root and dir")
	}
	return store, dir
}

func checkpointBlobPath(t *testing.T, store *Store, sessionID, anchor, digest string) string {
	t.Helper()
	rel, err := sourceblob.RelPath(digest)
	testutil.FailErr(t, "blob path", err)
	return filepath.Join(store.objects.Root(), rel)
}

func writeProjectFile(t *testing.T, projectDir, rel, body string) {
	t.Helper()
	abs := filepath.Join(projectDir, filepath.FromSlash(rel))
	testutil.FailErr(t, "mkdir parent", os.MkdirAll(filepath.Dir(abs), 0o755))
	testutil.FailErr(t, "write "+rel, os.WriteFile(abs, []byte(body), 0o644))
}

func TestCheckpointCapturesPreImageOnFirstTouchOnly(t *testing.T) {
	store, dir := newTestCheckpointStore(t)
	writeProjectFile(t, dir, "src/foo.go", "before")

	_, err := store.Open(t.Context(), "session", "anchor")
	testutil.FailErr(t, "open checkpoint", err)
	testutil.FailErr(t, "capture first touch", store.CapturePreImage(t.Context(), "session", "anchor", "src/foo.go", ""))

	writeProjectFile(t, dir, "src/foo.go", "after")
	testutil.FailErr(t, "capture second touch", store.CapturePreImage(t.Context(), "session", "anchor", "src/foo.go", ""))

	man, err := store.Load(t.Context(), "session", "anchor")
	testutil.FailErr(t, "load manifest", err)
	entry, ok := man.Paths["src/foo.go"]
	if !ok {
		t.Fatal("manifest missing the captured path")
	}
	if entry.Op != OpSnapshot {
		t.Fatalf("op = %q, want snapshot", entry.Op)
	}
	body, err := os.ReadFile(checkpointBlobPath(t, store, "session", "anchor", entry.SHA256))
	testutil.FailErr(t, "read blob", err)

	body, err = zstdcodec.Decompress(body)
	testutil.FailErr(t, "decompress checkpoint", err)
	if string(body) != "before" {
		t.Fatalf("blob = %q, want the pre-turn bytes %q", body, "before")
	}
}

func TestCheckpointRecordsAbsentForPathsCreatedByTheTurn(t *testing.T) {
	store, _ := newTestCheckpointStore(t)
	_, err := store.Open(t.Context(), "session", "anchor")
	testutil.FailErr(t, "open checkpoint", err)
	testutil.FailErr(t, "capture create", store.CapturePreImage(t.Context(), "session", "anchor", "src/new.go", ""))

	man, err := store.Load(t.Context(), "session", "anchor")
	testutil.FailErr(t, "load manifest", err)
	entry, ok := man.Paths["src/new.go"]
	if !ok {
		t.Fatal("manifest missing the created path")
	}
	if entry.Op != OpAbsent {
		t.Fatalf("op = %q, want absent so restore deletes the file", entry.Op)
	}
}

func TestCheckpointCoversTheProjectOverlay(t *testing.T) {
	store, dir := newTestCheckpointStore(t)
	blueprint := settingsoverlay.DirName() + "/blueprints/feature.md"
	suppressions := settingsoverlay.DirName() + "/ignores.yaml"
	writeProjectFile(t, dir, blueprint, "# plan\n")

	_, err := store.Open(t.Context(), "session", "anchor")
	testutil.FailErr(t, "open checkpoint", err)
	testutil.FailErr(t, "capture blueprint", store.CapturePreImage(t.Context(), "session", "anchor", blueprint, ""))
	testutil.FailErr(t, "capture new suppression", store.CapturePreImage(t.Context(), "session", "anchor", suppressions, ""))

	man, err := store.Load(t.Context(), "session", "anchor")
	testutil.FailErr(t, "load manifest", err)
	if len(man.Skipped) != 0 {
		t.Fatalf("nothing here is uncapturable, got skipped=%v", man.Skipped)
	}
	if entry := man.Paths[blueprint]; entry.Op != OpSnapshot {
		t.Fatalf("blueprint op = %q, want snapshot so rewind puts the old plan back", entry.Op)
	}
	if entry := man.Paths[suppressions]; entry.Op != OpAbsent {
		t.Fatalf("suppression op = %q, want absent so rewind removes a risk acceptance the turn added", entry.Op)
	}
	blob, err := os.ReadFile(checkpointBlobPath(t, store, "session", "anchor", man.Paths[blueprint].SHA256))
	testutil.FailErr(t, "read blob", err)

	blob, err = zstdcodec.Decompress(blob)
	testutil.FailErr(t, "decompress checkpoint", err)
	if string(blob) != "# plan\n" {
		t.Fatalf("blob = %q, want the pre-turn blueprint", blob)
	}
}

// Checkpoints stay outside the project tree.
func TestCheckpointWritesNothingIntoTheProjectTree(t *testing.T) {
	store, dir := newTestCheckpointStore(t)
	writeProjectFile(t, dir, ".env", "API_KEY=live-secret")
	before := projectTreeSnapshot(t, dir)

	_, err := store.Open(t.Context(), "session", "anchor")
	testutil.FailErr(t, "open checkpoint", err)
	testutil.FailErr(t, "capture gitignored secret", store.CapturePreImage(t.Context(), "session", "anchor", ".env", ""))
	testutil.FailErr(t, "write turn result", os.WriteFile(filepath.Join(dir, ".env"), []byte("API_KEY=rotated"), 0o644))

	man, err := store.Load(t.Context(), "session", "anchor")
	testutil.FailErr(t, "load manifest", err)
	if _, ok := man.Paths[".env"]; !ok {
		t.Fatal("capture must still cover a gitignored file — rewind restores what the turn touched")
	}
	if after := projectTreeSnapshot(t, dir); after != before {
		t.Fatalf("checkpointing added engine state to the project tree:\nbefore %v\nafter  %v", before, after)
	}
	blob, err := os.ReadFile(checkpointBlobPath(t, store, "session", "anchor", man.Paths[".env"].SHA256))
	testutil.FailErr(t, "read blob", err)

	blob, err = zstdcodec.Decompress(blob)
	testutil.FailErr(t, "decompress checkpoint", err)
	if string(blob) != "API_KEY=live-secret" {
		t.Fatalf("blob = %q, want the pre-turn bytes", blob)
	}
}

func TestReconcileCheckpointRootsKeepsAttachedRoots(t *testing.T) {
	stateRoot := t.TempDir()
	liveRoot := t.TempDir()
	orphanRoot := t.TempDir()
	for _, projectDir := range []string{liveRoot, orphanRoot} {
		store := New(stateRoot, projectDir, storetest.New(t, testdbseed.DefaultProjectID).Checkpoints)
		testutil.FailErr(t, "seed checkpoint root", os.MkdirAll(store.root, 0o700))
	}
	removed, err := ReconcileRoots(t.Context(), stateRoot, heldRoots{liveRoot})
	testutil.FailErr(t, "reconcile checkpoint roots", err)
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	if _, err := os.Stat(New(stateRoot, liveRoot, storetest.New(t, testdbseed.DefaultProjectID).Checkpoints).root); err != nil {
		t.Fatalf("live checkpoint root removed: %v", err)
	}
	if _, err := os.Stat(New(stateRoot, orphanRoot, storetest.New(t, testdbseed.DefaultProjectID).Checkpoints).root); !os.IsNotExist(err) {
		t.Fatalf("orphan checkpoint root survived: %v", err)
	}
}

// A link to a disk that is away still names its folder, and a root that cannot
// be resolved may name any.
func TestReconcileCheckpointRootsKeepsWhatARootMayName(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve base", err)
	disk, link, file := filepath.Join(base, "disk"), filepath.Join(base, "link"), filepath.Join(base, "file")
	testutil.FailErr(t, "link disk", os.Symlink(disk, link))
	testutil.FailErr(t, "create file", os.WriteFile(file, nil, 0o600))
	for name, tc := range map[string]struct {
		live         string
		disk, orphan bool
	}{
		"link to a missing disk": {link, true, false},
		"root below a file":      {filepath.Join(file, "root"), true, true},
	} {
		t.Run(name, func(t *testing.T) {
			stateRoot := t.TempDir()
			kept := map[string]bool{disk: tc.disk, filepath.Join(base, "orphan"): tc.orphan}
			trees := map[string]string{}
			for folder := range kept {
				trees[folder] = enginepaths.ProjectCheckpointDir(enginepaths.SessionCheckpointsRootUnder(stateRoot), folder)
				testutil.FailErr(t, "seed checkpoints", os.MkdirAll(trees[folder], 0o700))
			}
			_, err := ReconcileRoots(t.Context(), stateRoot, heldRoots{tc.live})
			testutil.FailErr(t, "reconcile checkpoint roots", err)
			for folder, want := range kept {
				if _, err := os.Stat(trees[folder]); (err == nil) != want {
					t.Errorf("checkpoints of %s kept: %v, want %v", filepath.Base(folder), err == nil, want)
				}
			}
		})
	}
}

// A root is stored with the letters somebody typed. Where the disk ignores case
// the folder's own name may differ, and the files are saved under the stored one.
func TestReconcileCheckpointRootsKeepsARootTypedInOtherLetters(t *testing.T) {
	stateRoot, base := t.TempDir(), t.TempDir()
	stored := testutil.FolderTypedInOtherLetters(t, base)
	store := New(stateRoot, stored, storetest.New(t, testdbseed.DefaultProjectID).Checkpoints)
	testutil.FailErr(t, "save checkpoints", os.MkdirAll(store.root, 0o700))
	removed, err := ReconcileRoots(t.Context(), stateRoot, heldRoots{stored})
	testutil.FailErr(t, "reconcile checkpoint roots", err)
	if _, statErr := os.Stat(store.root); statErr != nil || removed != 0 {
		t.Fatalf("an attached root lost its checkpoints: removed %d, %v", removed, statErr)
	}
}

// A folder that moves and leaves a link keeps everything its root had saved: a
// turn that is under way goes on, an interrupted rewind is found, the clean-up
// leaves both alone, and a detached root leaves nothing behind.
func TestCheckpointsOutliveAMoveBehindALink(t *testing.T) {
	store, dir := newTestCheckpointStore(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve base", err)
	folder, moved := filepath.Join(base, "folder"), filepath.Join(base, "moved")
	testutil.FailErr(t, "create folder", os.Rename(dir, folder))
	before := New(store.stateRoot, folder, store.references)
	writeProjectFile(t, folder, "first.txt", "first")
	writeProjectFile(t, folder, "second.txt", "second")
	man, err := before.Open(t.Context(), "session", "anchor")
	testutil.FailErr(t, "open checkpoint", err)
	testutil.FailErr(t, "capture before the move", before.CapturePreImage(t.Context(), "session", "anchor", "first.txt", ""))
	journal, err := NewJournal(before, man, "operation", "session", &sourcerewind.Operation{})
	testutil.FailErr(t, "start rewind", err)
	testutil.FailErr(t, "write journal", journal.Write())

	testutil.FailErr(t, "move folder", os.Rename(folder, moved))
	testutil.FailErr(t, "leave a link", os.Symlink(moved, folder))

	after := New(store.stateRoot, folder, store.references)
	testutil.FailErr(t, "capture after the move", after.CapturePreImage(t.Context(), "session", "anchor", "second.txt", ""))
	man, err = after.Load(t.Context(), "session", "anchor")
	testutil.FailErr(t, "load checkpoint", err)
	if len(man.Paths) != 2 {
		t.Errorf("the checkpoint holds %d files, want both", len(man.Paths))
	}
	removed, err := ReconcileRoots(t.Context(), store.stateRoot, heldRoots{folder})
	testutil.FailErr(t, "reconcile", err)
	if removed != 0 {
		t.Errorf("the clean-up removed %d trees of an attached root", removed)
	}
	_, err = LoadOperationJournal(store.stateRoot, sessionstore.RewindOperation{ID: "operation", SessionID: "session", AnchorMessageID: "anchor", ProjectDir: folder})
	testutil.FailErr(t, "find the interrupted rewind", err)

	keys, _ := RootKeys(folder)
	testutil.FailErr(t, "remove what the root saved", RemoveRootCheckpoints(store.stateRoot, keys))
	left, err := os.ReadDir(enginepaths.SessionCheckpointsRootUnder(store.stateRoot))
	testutil.FailErr(t, "list trees", err)
	if len(left) != 0 {
		t.Errorf("%d trees are left after the root went", len(left))
	}
}

// Earlier versions kept a rewind under the folder that the root named when it
// began. One that was interrupted after a move is found there and not cleaned up.
func TestRewindOfAnEarlierVersionIsFoundAfterAMove(t *testing.T) {
	store, dir := newTestCheckpointStore(t)
	link := filepath.Join(t.TempDir(), "link")
	testutil.FailErr(t, "link the old path", os.Symlink(dir, link))
	op := sessionstore.RewindOperation{ID: "operation", SessionID: "session", AnchorMessageID: "anchor", ProjectDir: link}
	cp := New(store.stateRoot, link, store.references)
	journal, err := NewJournal(cp, &Manifest{SessionID: "session", AnchorMessageID: "anchor", ProjectDir: link}, op.ID, op.SessionID, &sourcerewind.Operation{})
	testutil.FailErr(t, "start rewind", err)
	testutil.FailErr(t, "write journal", journal.Write())
	trees := enginepaths.SessionCheckpointsRootUnder(store.stateRoot)
	testutil.FailErr(t, "keep it as an earlier version did", os.Rename(
		filepath.Join(trees, enginepaths.SavedRootKey(link)), filepath.Join(trees, enginepaths.ProjectKey(link))))

	_, err = ReconcileRoots(t.Context(), store.stateRoot, heldRoots{link})
	testutil.FailErr(t, "reconcile", err)
	loaded, err := LoadOperationJournal(store.stateRoot, op)
	testutil.FailErr(t, "find the interrupted rewind", err)
	testutil.FailErr(t, "clean up earlier-version rewind", loaded.Cleanup(cp))
	if _, err := os.Stat(loaded.Path()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("earlier-version rewind journal still present after cleanup: err=%v", err)
	}
}

// Earlier versions stored a checkpoint under the folder's key rather than the
// saved link path. Loading and updating that checkpoint after a move behind a
// symlink must find it under its prior key while still refusing unrelated roots.
func TestCheckpointOfAnEarlierVersionIsFoundAndUpdatedAfterAMove(t *testing.T) {
	store, dir := newTestCheckpointStore(t)
	canonicalDir, err := filepath.EvalSymlinks(dir)
	testutil.FailErr(t, "resolve dir", err)
	link := filepath.Join(t.TempDir(), "link")
	testutil.FailErr(t, "link the old path", os.Symlink(canonicalDir, link))
	if enginepaths.SavedRootKey(link) == enginepaths.ProjectKey(link) {
		t.Fatal("symlink did not separate SavedRootKey and ProjectKey")
	}

	writeProjectFile(t, canonicalDir, "first.txt", "first")
	writeProjectFile(t, canonicalDir, "second.txt", "second")

	// Earlier version saved the checkpoint under the resolved folder key.
	earlier := New(store.stateRoot, canonicalDir, store.references)
	_, err = earlier.Open(t.Context(), "session", "anchor")
	testutil.FailErr(t, "open earlier checkpoint", err)
	testutil.FailErr(t, "capture earlier file", earlier.CapturePreImage(t.Context(), "session", "anchor", "first.txt", ""))

	after := New(store.stateRoot, link, store.references)
	man, err := after.Load(t.Context(), "session", "anchor")
	testutil.FailErr(t, "load earlier checkpoint via link", err)
	if _, ok := man.Paths["first.txt"]; !ok {
		t.Fatalf("loaded manifest missing first.txt: %+v", man.Paths)
	}

	testutil.FailErr(t, "update earlier checkpoint via link", after.CapturePreImage(t.Context(), "session", "anchor", "second.txt", ""))
	man, err = after.Load(t.Context(), "session", "anchor")
	testutil.FailErr(t, "reload updated checkpoint via link", err)
	if _, ok := man.Paths["first.txt"]; !ok {
		t.Fatalf("updated manifest missing first.txt: %+v", man.Paths)
	}
	if _, ok := man.Paths["second.txt"]; !ok {
		t.Fatalf("updated manifest missing second.txt: %+v", man.Paths)
	}

	other := New(store.stateRoot, t.TempDir(), store.references)
	if _, err := other.Load(t.Context(), "session", "anchor"); !errors.Is(err, checkpointrefs.ErrMissing) {
		t.Fatalf("unrelated root loaded moved checkpoint: %v", err)
	}
}

func projectTreeSnapshot(t *testing.T, root string) string {
	t.Helper()
	var paths []string
	testutil.FailErr(t, "walk project tree", filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		paths = append(paths, filepath.ToSlash(rel))
		return nil
	}))
	sort.Strings(paths)
	return strings.Join(paths, "\n")
}

func TestCheckpointSkipsOversizeFileRatherThanMarkingItAbsent(t *testing.T) {
	store, dir := newTestCheckpointStore(t)
	writeProjectFile(t, dir, "big.bin", strings.Repeat("x", sourceblob.MaxRevisionContentBytes+1))
	_, err := store.Open(t.Context(), "session", "anchor")
	testutil.FailErr(t, "open checkpoint", err)
	testutil.FailErr(t, "capture oversize", store.CapturePreImage(t.Context(), "session", "anchor", "big.bin", ""))

	man, err := store.Load(t.Context(), "session", "anchor")
	testutil.FailErr(t, "load manifest", err)
	if _, ok := man.Paths["big.bin"]; ok {
		// An absent entry would delete the uncaptured file on restore.
		t.Fatal("oversize file must not enter Paths")
	}
	if len(man.Skipped) != 1 || man.Skipped[0] != "big.bin" {
		t.Fatalf("skipped = %v, want [big.bin]", man.Skipped)
	}
}

// A file at the retention bound is captured byte-exact, so a rewind can
// restore every file a native edit may change.
func TestCheckpointCapturesAFileAtTheRetentionBound(t *testing.T) {
	store, dir := newTestCheckpointStore(t)
	body := strings.Repeat("x", sourceblob.MaxRevisionContentBytes)
	writeProjectFile(t, dir, "bound.txt", body)
	_, err := store.Open(t.Context(), "session", "anchor")
	testutil.FailErr(t, "open checkpoint", err)
	testutil.FailErr(t, "capture at bound", store.CapturePreImage(t.Context(), "session", "anchor", "bound.txt", ""))

	man, err := store.Load(t.Context(), "session", "anchor")
	testutil.FailErr(t, "load manifest", err)
	entry, ok := man.Paths["bound.txt"]
	if !ok || entry.Op != OpSnapshot || entry.Size != int64(len(body)) || len(man.Skipped) != 0 {
		t.Fatalf("entry = %+v skipped = %v, want a full snapshot", entry, man.Skipped)
	}
	captured, err := store.objects.GetSHA(entry.SHA256)
	testutil.FailErr(t, "read captured object", err)
	if string(captured) != body {
		t.Fatal("captured object does not round-trip the pre-turn bytes")
	}
}

func TestCheckpointCapEnforcedAndFlaggedTruncated(t *testing.T) {
	store, dir := newTestCheckpointStore(t)
	man, err := store.Open(t.Context(), "session", "anchor")
	testutil.FailErr(t, "open checkpoint", err)
	// Seeded absent paths place the next capture at the capacity boundary.
	for i := 0; i < MaxPaths-1; i++ {
		man.Paths["absent-"+strconv.Itoa(i)] = PathEntry{Op: OpAbsent}
	}
	testutil.FailErr(t, "seed near-cap checkpoint", store.write(t.Context(), man))
	writeProjectFile(t, dir, "last.go", "body")
	testutil.FailErr(t, "capture at limit", store.CapturePreImage(t.Context(), "session", "anchor", "last.go", ""))
	man, err = store.Load(t.Context(), "session", "anchor")
	testutil.FailErr(t, "load exact-limit manifest", err)
	if len(man.Paths) != MaxPaths || man.Truncated || man.Paths["last.go"].Op != OpSnapshot {
		t.Fatalf("exact-limit checkpoint: paths=%d truncated=%t last=%+v", len(man.Paths), man.Truncated, man.Paths["last.go"])
	}
	testutil.FailErr(t, "recapture at limit", store.CapturePreImage(t.Context(), "session", "anchor", "last.go", ""))
	man, err = store.Load(t.Context(), "session", "anchor")
	testutil.FailErr(t, "load recaptured manifest", err)
	if man.Truncated {
		t.Fatal("recapturing an existing path marked the checkpoint truncated")
	}
	for _, rel := range []string{"overflow.go", "another.go"} {
		testutil.FailErr(t, "capture over limit", store.CapturePreImage(t.Context(), "session", "anchor", rel, ""))
	}
	man, err = store.Load(t.Context(), "session", "anchor")
	testutil.FailErr(t, "load truncated manifest", err)
	if len(man.Paths) != MaxPaths || !man.Truncated {
		t.Fatalf("over-limit checkpoint: paths=%d truncated=%t", len(man.Paths), man.Truncated)
	}
}

// Rewind request IDs stay within checkpoint storage.
func TestCheckpointRejectsTraversalIDsRatherThanCleaningThem(t *testing.T) {
	store, dir := newTestCheckpointStore(t)
	writeProjectFile(t, dir, "secret.txt", "do not delete me")

	for _, id := range []string{"..", "../..", "a/b", `a\b`, ".hidden", "/abs", ""} {
		if _, err := store.Open(t.Context(), id, "anchor"); err == nil {
			t.Fatalf("Open accepted unsafe session id %q", id)
		}
		if _, err := store.Open(t.Context(), "session", id); err == nil {
			t.Fatalf("Open accepted unsafe anchor id %q", id)
		}
		if _, err := store.Load(t.Context(), id, "anchor"); !errors.Is(err, checkpointrefs.ErrMissing) {
			t.Fatalf("Load(%q) = %v, want ErrMissing", id, err)
		}
		testutil.FailErr(t, "DropAnchor must be inert for "+id, store.DropAnchor(t.Context(), id, "anchor"))
	}

	if _, err := os.Stat(filepath.Join(dir, "secret.txt")); err != nil {
		t.Fatalf("a traversal id reached outside the checkpoint store: %v", err)
	}
}

func TestCheckpointLoadMissingAnchorIsTyped(t *testing.T) {
	store, _ := newTestCheckpointStore(t)
	if _, err := store.Load(t.Context(), "session", "nope"); !errors.Is(err, checkpointrefs.ErrMissing) {
		t.Fatalf("err = %v, want ErrMissing", err)
	}
}
