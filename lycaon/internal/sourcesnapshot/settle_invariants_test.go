package sourcesnapshot

import (
	"context"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testutil"
)

func diskContentHashes(t *testing.T, root string) map[string]string {
	t.Helper()
	out := make(map[string]string)
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		out[filepath.ToSlash(rel)] = sourceblob.ContentSHA(data)
		return nil
	})
	testutil.FailErr(t, "walk disk tree", err)
	return out
}

func snapshotContentHashes(t *testing.T, store *Store, snapshot Snapshot) map[string]string {
	t.Helper()
	out := make(map[string]string)
	testutil.FailErr(t, "read snapshot entries", store.ForEachEntry(t.Context(), snapshot.ID, func(entry Entry) error {
		out[entry.Path] = entry.SHA256
		return nil
	}))
	return out
}

func countQuietWaits(t *testing.T) *atomic.Int64 {
	t.Helper()
	return repochangetest.CountQuietWaits(t)
}

// TestSettledCaptureContainsEveryEarlierWrite verifies I2 (and I1 on Store.Ensure):
// over generated bursts of creates, writes, renames, deletes, and nested
// directories issued with no pause before Ensure on a watched root with a
// provable barrier, the returned snapshot equals the tree on disk and takes
// zero timed waits.
func TestSettledCaptureContainsEveryEarlierWrite(t *testing.T) {
	store := openSnapshotStore(t)
	root := t.TempDir()
	writeSource(t, root, "seed.go", "package seed\n")
	coverRoot(t, root)

	waits := countQuietWaits(t)

	initial, err := store.Ensure(t.Context(), Request{Roots: []Root{{Path: root}}})
	testutil.FailErr(t, "initial Ensure", err)
	if initial.Quality != CaptureExact {
		t.Fatalf("initial quality = %q, want exact", initial.Quality)
	}

	rng := rand.New(rand.NewPCG(201, 202))
	live := []string{"seed.go"}
	seq := 0

	for round := range 12 {
		burstSize := 1 + rng.IntN(6)
		for range burstSize {
			seq++
			op := rng.IntN(5)
			switch {
			case op == 0 || len(live) == 0:
				rel := fmt.Sprintf("f_%03d.go", seq)
				writeSource(t, root, rel, fmt.Sprintf("package p // create %d\n", seq))
				live = append(live, rel)
			case op == 1:
				rel := fmt.Sprintf("nested_%d/deep_%d/f_%03d.go", rng.IntN(3), rng.IntN(2), seq)
				writeSource(t, root, rel, fmt.Sprintf("package nested // %d\n", seq))
				live = append(live, rel)
			case op == 2:
				idx := rng.IntN(len(live))
				writeSource(t, root, live[idx], fmt.Sprintf("package p // edit %d\n", seq))
			case op == 3:
				idx := rng.IntN(len(live))
				oldRel := live[idx]
				newRel := fmt.Sprintf("moved_%d/r_%03d.go", rng.IntN(3), seq)
				newAbs := filepath.Join(root, filepath.FromSlash(newRel))
				testutil.FailErr(t, "mkdir rename target", os.MkdirAll(filepath.Dir(newAbs), 0o755))
				testutil.FailErr(t, "rename", os.Rename(filepath.Join(root, filepath.FromSlash(oldRel)), newAbs))
				live[idx] = newRel
			default:
				idx := rng.IntN(len(live))
				testutil.FailErr(t, "delete", os.Remove(filepath.Join(root, filepath.FromSlash(live[idx]))))
				live = append(live[:idx], live[idx+1:]...)
			}
		}

		// Issue Ensure immediately with no pause, alternating ordinary and authoritative.
		req := Request{Roots: []Root{{Path: root}}, Settle: round%2 == 1}
		snap, err := store.Ensure(t.Context(), req)
		testutil.FailErr(t, fmt.Sprintf("round %d Ensure", round), err)
		if snap.Quality != CaptureExact {
			t.Fatalf("round %d quality = %q, want exact", round, snap.Quality)
		}

		want := diskContentHashes(t, root)
		got := snapshotContentHashes(t, store, snap)
		if len(got) != len(want) {
			t.Fatalf("round %d file count = %d, want %d\ngot=%v\nwant=%v", round, len(got), len(want), got, want)
		}
		for path, wantHash := range want {
			if got[path] != wantHash {
				t.Fatalf("round %d path %q hash = %q, want %q", round, path, got[path], wantHash)
			}
		}
	}

	if got := waits.Load(); got != 0 {
		t.Fatalf("timed waits taken across proven captures = %d, want 0", got)
	}
}

// TestUnprovableAndUnsettledBarrierBehaviour verifies I3:
// - With the barrier forced unproven via SentinelDeviceCheckForTest:
//   - ordinary capture takes exactly one timed wait and trusts events
//   - authoritative capture (Request.Settle) verifies content directly
//   - With the barrier unsettled (delivery blocked past maxWait), the capture
//     is published as CaptureObserved, never CaptureExact.
func TestUnprovableAndUnsettledBarrierBehaviour(t *testing.T) {
	t.Run("unproven ordinary path takes one timed wait and trusts events", func(t *testing.T) {
		repochangetest.DisableSentinel(t)
		store := openSnapshotStore(t)
		root := t.TempDir()
		writeSource(t, root, "a.go", "package a\n")
		coverRoot(t, root)

		if _, err := store.Ensure(t.Context(), Request{Roots: []Root{{Path: root}}}); err != nil {
			t.Fatalf("initial Ensure: %v", err)
		}
		// Drain any trailing setup event from the sentinel-less watcher before measuring.
		if !repochange.WaitQuiet(t.Context(), root, 2*repochange.DefaultDebounce, 2*time.Second) {
			t.Fatal("setup WaitQuiet did not reach quiet")
		}

		waits := countQuietWaits(t)
		surveys := surveyCount(t, store)

		snap, err := store.Ensure(t.Context(), Request{Roots: []Root{{Path: root}}})
		testutil.FailErr(t, "ordinary Ensure under unproven barrier", err)
		if snap.Quality != CaptureExact {
			t.Fatalf("quality = %q, want exact", snap.Quality)
		}
		if got := waits.Load(); got != 1 {
			t.Fatalf("timed waits = %d, want 1", got)
		}
		if got := surveys(); got != 0 {
			t.Fatalf("surveys = %d, want 0 (ordinary unproven path trusts events)", got)
		}
	})

	t.Run("unproven authoritative path verifies content directly", func(t *testing.T) {
		repochangetest.DisableSentinel(t)
		store := openSnapshotStore(t)
		root := t.TempDir()
		writeSource(t, root, "a.go", "package a // v1\n")
		coverRoot(t, root)

		if _, err := store.Ensure(t.Context(), Request{Roots: []Root{{Path: root}}}); err != nil {
			t.Fatalf("initial Ensure: %v", err)
		}

		// Hold debounce so events do not arrive on their own; VerifyContent must read disk directly.
		restoreDebounce := repochange.UseDebounce(t.Context(), 10*time.Second)
		t.Cleanup(restoreDebounce)

		waits := countQuietWaits(t)
		surveys := surveyCount(t, store)

		writeSource(t, root, "a.go", "package a // v2\n")
		snap, err := store.Ensure(t.Context(), Request{Roots: []Root{{Path: root}}, Settle: true})
		testutil.FailErr(t, "authoritative Ensure under unproven barrier", err)
		if got := waits.Load(); got != 0 {
			t.Fatalf("timed waits = %d, want 0 (authoritative path verifies content)", got)
		}
		if got := surveys(); got == 0 {
			t.Fatal("surveys = 0, want >= 1 (authoritative unproven path must verify content)")
		}
		got := snapshotContentHashes(t, store, snap)
		want := diskContentHashes(t, root)
		if got["a.go"] != want["a.go"] {
			t.Fatalf("a.go hash = %q, want %q", got["a.go"], want["a.go"])
		}
	})

	t.Run("unsettled barrier publishes observed quality", func(t *testing.T) {
		store := openSnapshotStore(t)
		root := t.TempDir()
		writeSource(t, root, "a.go", "package a // v1\n")
		coverRoot(t, root)

		if _, err := store.Ensure(t.Context(), Request{Roots: []Root{{Path: root}}}); err != nil {
			t.Fatalf("initial Ensure: %v", err)
		}

		for _, authoritative := range []bool{false, true} {
			release := make(chan struct{})
			var once sync.Once
			unregister := repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
				if filepath.Clean(ev.ProjectDir) != filepath.Clean(root) {
					return
				}
				once.Do(func() {
					<-release
				})
			})

			writeSource(t, root, "a.go", fmt.Sprintf("package a // settle=%v\n", authoritative))
			snap, err := store.Ensure(t.Context(), Request{Roots: []Root{{Path: root}}, Settle: authoritative})
			close(release)
			unregister()
			// Drain any trailing event before next subcase.
			repochange.SettleRootStatus(t.Context(), root, 2*time.Second)

			testutil.FailErr(t, fmt.Sprintf("Ensure(Settle=%v)", authoritative), err)
			if snap.Quality != CaptureObserved {
				t.Fatalf("Settle=%v: quality = %q, want %q (never exact when unsettled)", authoritative, snap.Quality, CaptureObserved)
			}
		}
	})

	t.Run("barrier timeout verifies content directly without trusting stale deltas", func(t *testing.T) {
		store := openSnapshotStore(t)
		root := t.TempDir()
		writeSource(t, root, "a.go", "package a // v1\n")
		coverRoot(t, root)

		initial, err := store.Ensure(t.Context(), Request{Roots: []Root{{Path: root}}})
		testutil.FailErr(t, "initial Ensure", err)
		if initial.Quality != CaptureExact {
			t.Fatalf("initial quality = %q, want exact", initial.Quality)
		}

		// Hold debounce so the edit below is not delivered to deltaTracker while
		// the platform watcher barrier reports a timeout.
		restoreDebounce := repochange.UseDebounce(t.Context(), 10*time.Second)
		t.Cleanup(restoreDebounce)
		store.settleRoot = func(context.Context, string, time.Duration) repochange.SettleStatus {
			return repochange.SettleBarrierTimedOut
		}

		writeSource(t, root, "a.go", "package a // v2\n")
		surveys := surveyCount(t, store)
		snap, err := store.Ensure(t.Context(), Request{Roots: []Root{{Path: root}}})
		testutil.FailErr(t, "Ensure under barrier timeout", err)
		if snap.Quality != CaptureExact {
			t.Fatalf("quality = %q, want %q", snap.Quality, CaptureExact)
		}
		if snap.MerkleSHA256 == initial.MerkleSHA256 {
			t.Fatal("barrier timeout reused stale snapshot instead of reading updated disk content")
		}
		if got := surveys(); got < 2 {
			t.Fatalf("surveys = %d, want >= 2 (direct survey + confirming survey)", got)
		}
		got := snapshotContentHashes(t, store, snap)
		want := diskContentHashes(t, root)
		if got["a.go"] != want["a.go"] {
			t.Fatalf("a.go hash = %q, want %q", got["a.go"], want["a.go"])
		}

		// The fallback must not promote an untrusted delta baseline: a subsequent
		// quiet Ensure must resurvey rather than trusting incremental deltas.
		store.settleRoot = func(context.Context, string, time.Duration) repochange.SettleStatus {
			return repochange.SettleQuiet
		}
		afterSurveys := surveyCount(t, store)
		next, err := store.Ensure(t.Context(), Request{Roots: []Root{{Path: root}}})
		testutil.FailErr(t, "Ensure after barrier timeout", err)
		if next.Quality != CaptureExact {
			t.Fatalf("next quality = %q, want %q", next.Quality, CaptureExact)
		}
		if got := afterSurveys(); got == 0 {
			t.Fatal("barrier timeout promoted an untrusted delta baseline")
		}
	})

	t.Run("barrier timeout publishes observed quality on a continuously changing tree", func(t *testing.T) {
		store := openSnapshotStore(t)
		root := t.TempDir()
		writeSource(t, root, "a.go", "package a // v0\n")
		coverRoot(t, root)

		store.settleRoot = func(context.Context, string, time.Duration) repochange.SettleStatus {
			return repochange.SettleBarrierTimedOut
		}
		var step atomic.Int64
		store.onSurvey = func(string) {
			n := step.Add(1)
			writeSource(t, root, "a.go", fmt.Sprintf("package a // moving-%d\n", n))
		}
		snap, err := store.Ensure(t.Context(), Request{Roots: []Root{{Path: root}}})
		testutil.FailErr(t, "Ensure on changing tree under barrier timeout", err)
		if snap.Quality != CaptureObserved {
			t.Fatalf("changing tree quality = %q, want %q", snap.Quality, CaptureObserved)
		}
	})
}
