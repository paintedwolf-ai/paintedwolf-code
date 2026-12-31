package checkpoint

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/store/checkpointrefs"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/sourcerewind"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCheckpointCaptureFailedOpenPreservesCurrentInterval(t *testing.T) {
	t.Parallel()
	store, dir := newTestCheckpointStore(t)
	var capture Capture
	writeProjectFile(t, dir, "main.go", "before")
	testutil.FailErr(t, "open first anchor", capture.Open(t.Context(), store, "session", "first"))
	capture.RecordPath(t.Context(), store, "session", "", "main.go")
	writeProjectFile(t, dir, "main.go", "after")
	if err := capture.Open(t.Context(), store, "session", "../invalid"); err == nil {
		t.Fatal("invalid anchor was accepted")
	}
	capture.RecordPath(t.Context(), store, "session", "", "main.go")
	manifest, err := store.Load(t.Context(), "session", "first")
	testutil.FailErr(t, "load first anchor", err)
	blob, err := store.objects.GetSHA(manifest.Paths["main.go"].SHA256)
	testutil.FailErr(t, "read pre-image", err)
	if string(blob) != "before" {
		t.Fatalf("pre-image changed to %q", blob)
	}
}

func TestCheckpointCaptureSerializesFirstTouchesAndReset(t *testing.T) {
	t.Parallel()
	store, dir := newTestCheckpointStore(t)
	var capture Capture
	writeProjectFile(t, dir, "main.go", "before")
	testutil.FailErr(t, "open anchor", capture.Open(t.Context(), store, "session", "anchor"))
	var workers sync.WaitGroup
	for range 16 {
		workers.Go(func() { capture.RecordPath(t.Context(), store, "session", "", "main.go") })
	}
	workers.Wait()
	capture.Reset("session")
	capture.RecordPath(t.Context(), store, "session", "", "later.go")
	manifest, err := store.Load(t.Context(), "session", "anchor")
	testutil.FailErr(t, "load anchor", err)
	if len(manifest.Paths) != 1 {
		t.Fatalf("capture escaped its interval: %+v", manifest.Paths)
	}
	if _, ok := manifest.Paths["main.go"]; !ok {
		t.Fatal("concurrent touches lost the file")
	}
}

func TestCheckpointMultiRootSamePathDifferentContentsAndCoverage(t *testing.T) {
	t.Parallel()
	store, dirA := newTestCheckpointStore(t)
	dirB := t.TempDir()
	writeProjectFile(t, dirA, "shared.txt", "from-root-a")
	writeProjectFile(t, dirB, "shared.txt", "from-root-b")

	var capture Capture
	testutil.FailErr(t, "open anchor", capture.Open(t.Context(), store, "session", "anchor"))
	capture.RecordPathInDir(t.Context(), store, "session", "root-a", dirA, "shared.txt")
	capture.RecordPathInDir(t.Context(), store, "session", "root-b", dirB, "shared.txt")

	manifest, err := store.Load(t.Context(), "session", "anchor")
	testutil.FailErr(t, "load anchor", err)
	if len(manifest.Paths) != 2 {
		t.Fatalf("manifest paths = %d, want 2: %+v", len(manifest.Paths), manifest.Paths)
	}
	entryA := manifest.Paths[entryKey("root-a", "shared.txt")]
	entryB := manifest.Paths[entryKey("root-b", "shared.txt")]
	blobA, err := store.objects.GetSHA(entryA.SHA256)
	testutil.FailErr(t, "read root-a blob", err)
	blobB, err := store.objects.GetSHA(entryB.SHA256)
	testutil.FailErr(t, "read root-b blob", err)
	if string(blobA) != "from-root-a" || string(blobB) != "from-root-b" {
		t.Fatalf("blobs = (%q, %q), want (from-root-a, from-root-b)", blobA, blobB)
	}

	proj := &project.Project{
		Roots: []project.Root{
			{ID: "root-a", Path: dirA},
			{ID: "root-b", Path: dirB},
		},
	}
	op := &sourcerewind.Operation{}
	// Both folders still match their captured pre-images: coverage passes.
	if err := CheckCoverage(t.Context(), store.stateRoot, store.references, proj, "session", []string{"anchor"}, op); err != nil {
		t.Fatalf("unchanged multi-root coverage failed: %v", err)
	}

	// Mutating only root-b must block rewind with root-b/shared.txt, not root-a.
	writeProjectFile(t, dirB, "shared.txt", "mutated-root-b")
	err = CheckCoverage(t.Context(), store.stateRoot, store.references, proj, "session", []string{"anchor"}, op)
	var blocked *sourceledger.RewindBlockedError
	if !errors.As(err, &blocked) {
		t.Fatalf("expected RewindBlockedError, got %v", err)
	}
	if len(blocked.Issues) != 1 || blocked.Issues[0].RootID != "root-b" || blocked.Issues[0].Path != "shared.txt" || blocked.Issues[0].Code != "unrecorded_change" {
		t.Fatalf("issues = %+v, want single root-b/shared.txt unrecorded_change", blocked.Issues)
	}
}

type failNPutRefs struct {
	References
	remainingFails int
}

func (f *failNPutRefs) PutCheckpoint(ctx context.Context, root, priorRoot, session, anchor, sealed, manifest string, objects []checkpointrefs.Object) error {
	if f.remainingFails > 0 {
		f.remainingFails--
		return errors.New("simulated checkpoint write failure")
	}
	return f.References.PutCheckpoint(ctx, root, priorRoot, session, anchor, sealed, manifest, objects)
}

func TestCheckpointFailedCaptureMarksIncompleteAndNeverRecapturesAfterReload(t *testing.T) {
	t.Parallel()
	baseStore, dir := newTestCheckpointStore(t)
	refs := &failNPutRefs{References: baseStore.references}
	store := New(baseStore.stateRoot, dir, refs)

	writeProjectFile(t, dir, "main.go", "original")
	var capture Capture
	testutil.FailErr(t, "open anchor", capture.Open(t.Context(), store, "session", "anchor"))

	// Fail the pre-image save; the checkpoint must be marked incomplete.
	refs.remainingFails = 1
	capture.RecordPath(t.Context(), store, "session", "", "main.go")

	// Mutate the file, simulate reload with a fresh Capture, and re-open/touch.
	writeProjectFile(t, dir, "main.go", "mutated-after-failure")
	var reloaded Capture
	testutil.FailErr(t, "reopen after reload", reloaded.Open(t.Context(), store, "session", "anchor"))
	reloaded.RecordPath(t.Context(), store, "session", "", "main.go")

	manifest, err := store.Load(t.Context(), "session", "anchor")
	testutil.FailErr(t, "load anchor", err)
	if !manifest.Truncated {
		t.Fatal("failed capture did not mark checkpoint truncated/incomplete")
	}
	if _, captured := manifest.Paths["main.go"]; captured {
		t.Fatalf("mutated file was captured after failed save and reload: %+v", manifest.Paths["main.go"])
	}
	if _, err := os.Stat(filepath.Join(dir, "main.go")); err != nil {
		t.Fatalf("stat main.go: %v", err)
	}
}

func TestCheckpointTwoFailedWritesInARowRetriesIncompleteMarkOnNextCapture(t *testing.T) {
	t.Parallel()
	baseStore, dir := newTestCheckpointStore(t)
	refs := &failNPutRefs{References: baseStore.references}
	store := New(baseStore.stateRoot, dir, refs)

	writeProjectFile(t, dir, "first.go", "one")
	writeProjectFile(t, dir, "second.go", "two")
	var capture Capture
	testutil.FailErr(t, "open anchor", capture.Open(t.Context(), store, "session", "anchor"))

	// Both CapturePreImage AND its MarkTruncated fallback fail (two consecutive write failures).
	refs.remainingFails = 2
	capture.RecordPath(t.Context(), store, "session", "", "first.go")

	manifest, err := store.Load(t.Context(), "session", "anchor")
	testutil.FailErr(t, "load after double failure", err)
	if !manifest.Truncated {
		t.Fatal("manifest must stay marked truncated via durable fallback while reference writes are failing")
	}

	// Next capture retries MarkTruncated (now succeeding) and refuses to capture second.go.
	capture.RecordPath(t.Context(), store, "session", "", "second.go")
	manifest, err = store.Load(t.Context(), "session", "anchor")
	testutil.FailErr(t, "load after retry", err)
	if !manifest.Truncated {
		t.Fatal("pending incomplete mark was not retried on next capture")
	}
	if len(manifest.Paths) != 0 {
		t.Fatalf("paths captured despite pending incomplete mark: %+v", manifest.Paths)
	}
}

func TestCheckpointUnknownRootIDMarksIncompleteWithoutReadingActiveFolder(t *testing.T) {
	t.Parallel()
	store, activeDir := newTestCheckpointStore(t)
	writeProjectFile(t, activeDir, "shared.txt", "active-folder-content")

	var capture Capture
	testutil.FailErr(t, "open anchor", capture.Open(t.Context(), store, "session", "anchor"))
	// A non-empty rootID with an unresolved (empty) rootDir must mark incomplete
	// rather than reading activeDir and labeling it with the other rootID.
	capture.RecordPathInDir(t.Context(), store, "session", "stale-root", "", "shared.txt")

	manifest, err := store.Load(t.Context(), "session", "anchor")
	testutil.FailErr(t, "load anchor", err)
	if !manifest.Truncated {
		t.Fatal("unresolved rootID did not mark checkpoint incomplete")
	}
	if len(manifest.Paths) != 0 {
		t.Fatalf("active folder file was mislabeled under unresolved rootID: %+v", manifest.Paths)
	}
}

func TestCheckpointTwoFailedWritesThenNewCheckpointMarksOldIncomplete(t *testing.T) {
	t.Parallel()
	baseStore, dir := newTestCheckpointStore(t)
	refs := &failNPutRefs{References: baseStore.references}
	store := New(baseStore.stateRoot, dir, refs)

	writeProjectFile(t, dir, "first.go", "one")
	writeProjectFile(t, dir, "second.go", "two")
	var capture Capture
	testutil.FailErr(t, "open first anchor", capture.Open(t.Context(), store, "session", "first"))

	// Both CapturePreImage and its MarkTruncated fallback fail on the first anchor.
	refs.remainingFails = 2
	capture.RecordPath(t.Context(), store, "session", "", "first.go")

	// Opening the next anchor must flush the pending incomplete mark for the old anchor,
	// while keeping the new anchor clean and usable.
	testutil.FailErr(t, "open second anchor", capture.Open(t.Context(), store, "session", "second"))
	capture.RecordPath(t.Context(), store, "session", "", "second.go")

	oldManifest, err := store.Load(t.Context(), "session", "first")
	testutil.FailErr(t, "load first anchor", err)
	if !oldManifest.Truncated {
		t.Fatal("old checkpoint was not marked incomplete when next checkpoint opened")
	}
	newManifest, err := store.Load(t.Context(), "session", "second")
	testutil.FailErr(t, "load second anchor", err)
	if newManifest.Truncated {
		t.Fatal("new checkpoint was unexpectedly marked truncated")
	}
	if _, ok := newManifest.Paths["second.go"]; !ok {
		t.Fatalf("new checkpoint did not capture second.go: %+v", newManifest.Paths)
	}
}

func TestCheckpointIncompleteMarkSurvivesRestartAfterWriteFailure(t *testing.T) {
	t.Parallel()
	baseStore, folder := newTestCheckpointStore(t)
	// The project names its root through a link, so its path and its folder differ.
	dir := filepath.Join(t.TempDir(), "link")
	testutil.FailErr(t, "link project", os.Symlink(folder, dir))
	refs := &failNPutRefs{References: baseStore.references}
	store := New(baseStore.stateRoot, dir, refs)

	writeProjectFile(t, dir, "first.go", "one")
	var capture Capture
	testutil.FailErr(t, "open anchor", capture.Open(t.Context(), store, "session", "anchor"))

	// Both CapturePreImage AND its MarkTruncated fallback fail against the DB reference store.
	refs.remainingFails = 2
	capture.RecordPath(t.Context(), store, "session", "", "first.go")

	// Simulate a process restart: a fresh Store with no in-memory Capture state loads the anchor.
	restartedStore := New(baseStore.stateRoot, dir, baseStore.references)
	manifest, err := restartedStore.Load(t.Context(), "session", "anchor")
	testutil.FailErr(t, "load after restart", err)
	if !manifest.Truncated {
		t.Fatal("incomplete checkpoint lost its truncated mark across restart")
	}

	// Rewind coverage check after restart must refuse with capture_incomplete.
	proj := &project.Project{Roots: []project.Root{{ID: "root-a", Path: dir}}}
	covErr := CheckCoverage(t.Context(), baseStore.stateRoot, baseStore.references, proj, "session", []string{"anchor"}, &sourcerewind.Operation{})
	var blocked *sourceledger.RewindBlockedError
	if !errors.As(covErr, &blocked) {
		t.Fatalf("expected RewindBlockedError after restart, got %v", covErr)
	}
	if len(blocked.Issues) != 1 || blocked.Issues[0].Code != "capture_incomplete" {
		t.Fatalf("issues = %+v, want capture_incomplete", blocked.Issues)
	}

	// MarkTruncated on a missing anchor must NOT write a truncated marker on disk.
	if err := restartedStore.MarkTruncated(t.Context(), "session", "missing-anchor"); !errors.Is(err, checkpointrefs.ErrMissing) {
		t.Fatalf("MarkTruncated(missing) = %v, want ErrMissing", err)
	}
	if restartedStore.hasTruncatedMarker("session", "missing-anchor") {
		t.Fatal("MarkTruncated wrote a truncated marker for ErrMissing")
	}
}

// A checkpoint saved under the folder's key is resumed once the project names
// that folder through a link. It stays incomplete, and keeps its content,
// whether the failed capture came before or after the change.
func TestResumedCheckpointUnderEarlierKeyStaysIncomplete(t *testing.T) {
	t.Parallel()
	for name, failBefore := range map[string]bool{"failed before": true, "failed after": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			baseStore, dir := newTestCheckpointStore(t)
			folder, err := filepath.EvalSymlinks(dir)
			testutil.FailErr(t, "resolve folder", err)
			link := filepath.Join(t.TempDir(), "link")
			testutil.FailErr(t, "link project", os.Symlink(folder, link))
			refs := &failNPutRefs{References: baseStore.references}
			writeProjectFile(t, folder, "first.go", "one")
			writeProjectFile(t, folder, "missed.go", "two")
			writeProjectFile(t, folder, "later.go", "three")
			failCapture := func(capture *Capture, store *Store) {
				refs.remainingFails = 2
				capture.RecordPath(t.Context(), store, "session", "", "missed.go")
				if refs.remainingFails != 0 {
					t.Fatalf("capture left %d planned write failures unused", refs.remainingFails)
				}
			}

			earlier := New(baseStore.stateRoot, folder, refs)
			var before Capture
			testutil.FailErr(t, "open under the folder", before.Open(t.Context(), earlier, "session", "anchor"))
			before.RecordPath(t.Context(), earlier, "session", "", "first.go")
			if failBefore {
				failCapture(&before, earlier)
			}

			resumed := New(baseStore.stateRoot, link, refs)
			var after Capture
			testutil.FailErr(t, "resume through the link", after.Open(t.Context(), resumed, "session", "anchor"))
			if !failBefore {
				failCapture(&after, resumed)
			}

			assertIncomplete := func(when string) {
				t.Helper()
				proj := &project.Project{Roots: []project.Root{{ID: "root-a", Path: link}}}
				covErr := CheckCoverage(t.Context(), baseStore.stateRoot, baseStore.references, proj, "session", []string{"anchor"}, &sourcerewind.Operation{})
				var blocked *sourceledger.RewindBlockedError
				if !errors.As(covErr, &blocked) || !slices.ContainsFunc(blocked.Issues, func(issue sourceledger.RewindIssue) bool {
					return issue.Code == "capture_incomplete"
				}) {
					t.Errorf("%s: rewind coverage = %v, want capture_incomplete", when, covErr)
				}
				manifest, err := New(baseStore.stateRoot, link, baseStore.references).Load(t.Context(), "session", "anchor")
				testutil.FailErr(t, "load after restart", err)
				if !manifest.Truncated {
					t.Errorf("%s: resumed checkpoint looks complete", when)
				}
				if _, captured := manifest.Paths["later.go"]; captured {
					t.Errorf("%s: incomplete checkpoint captured a later file", when)
				}
				content, err := resumed.objects.GetSHA(manifest.Paths["first.go"].SHA256)
				testutil.FailErr(t, "read content captured under the folder", err)
				if string(content) != "one" {
					t.Errorf("%s: captured content = %q, want %q", when, content, "one")
				}
			}
			assertIncomplete("resumed")

			// A fresh capture has no memory of the failure and must not write the
			// checkpoint back as complete.
			var restarted Capture
			testutil.FailErr(t, "reopen after restart", restarted.Open(t.Context(), resumed, "session", "anchor"))
			restarted.RecordPath(t.Context(), resumed, "session", "", "later.go")
			assertIncomplete("after a later capture")
		})
	}
}

func TestCheckpointIncompleteMarkSurvivesRestartWhenContextCanceled(t *testing.T) {
	t.Parallel()
	store, dir := newTestCheckpointStore(t)
	var capture Capture
	testutil.FailErr(t, "open anchor", capture.Open(t.Context(), store, "session", "anchor"))

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	capture.MarkIncomplete(canceled, store, "session")

	restartedStore := New(store.stateRoot, dir, store.references)
	manifest, err := restartedStore.Load(t.Context(), "session", "anchor")
	testutil.FailErr(t, "load after canceled mark and restart", err)
	if !manifest.Truncated {
		t.Fatal("incomplete checkpoint lost its truncated mark after canceled context and restart")
	}
}
