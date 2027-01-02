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
	"github.com/lycaon/lycaon/internal/project"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/checkpointrefs"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/sourceledger"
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

// A folder that moves and leaves a link keeps everything its root had saved: a
// turn that is under way goes on, an interrupted rewind is found, and a detached root leaves nothing behind.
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
	_, err = LoadOperationJournal(store.stateRoot, sessionstore.RewindOperation{ID: "operation", SessionID: "session", AnchorMessageID: "anchor", ProjectDir: folder})
	testutil.FailErr(t, "find the interrupted rewind", err)

	keys := RootKeys(folder)
	testutil.FailErr(t, "remove what the root saved", RemoveRootCheckpoints(store.stateRoot, keys))
	left, err := os.ReadDir(enginepaths.SessionCheckpointsRootUnder(store.stateRoot))
	testutil.FailErr(t, "list trees", err)
	if len(left) != 0 {
		t.Errorf("%d trees are left after the root went", len(left))
	}
}

// Earlier versions kept a rewind under the folder that the root named when it
// began. One that was interrupted after a move is found there.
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

	loaded, err := LoadOperationJournal(store.stateRoot, op)
	testutil.FailErr(t, "find the interrupted rewind", err)
	testutil.FailErr(t, "clean up earlier-version rewind", loaded.Cleanup(cp))
	if _, err := os.Stat(loaded.path); !errors.Is(err, os.ErrNotExist) {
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

func TestCheckpointCoveragePreservesEdgeWhitespaceFilenames(t *testing.T) {
	store, dir := newTestCheckpointStore(t)
	const rootID = "root-1"
	writeProjectFile(t, dir, "note.txt", "plain")
	writeProjectFile(t, dir, "note.txt ", "trailing")
	writeProjectFile(t, dir, " lead.txt", "leading")

	_, err := store.Open(t.Context(), "session", "anchor")
	testutil.FailErr(t, "open checkpoint", err)
	testutil.FailErr(t, "capture trailing", store.CapturePreImage(t.Context(), "session", "anchor", "note.txt ", rootID))
	testutil.FailErr(t, "capture leading", store.CapturePreImage(t.Context(), "session", "anchor", " lead.txt", rootID))

	// Mutate only the trailing-space file; the plain neighbour stays unchanged.
	writeProjectFile(t, dir, "note.txt ", "modified-trailing")

	p := &project.Project{
		ID:    "proj-1",
		Roots: []project.Root{{ID: rootID, Path: dir}},
	}
	err = CheckCoverage(t.Context(), store.stateRoot, store.references, p, "session", []string{"anchor"}, &sourcerewind.Operation{})
	var blocked *sourceledger.RewindBlockedError
	if !errors.As(err, &blocked) {
		t.Fatalf("CheckCoverage err = %v, want RewindBlockedError for modified trailing-space file", err)
	}
	if len(blocked.Issues) != 1 || blocked.Issues[0].Path != "note.txt " || blocked.Issues[0].Code != "unrecorded_change" {
		t.Fatalf("blocked issues = %+v, want single unrecorded_change for %q", blocked.Issues, "note.txt ")
	}
}
