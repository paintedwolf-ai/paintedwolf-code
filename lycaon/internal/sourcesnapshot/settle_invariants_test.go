package sourcesnapshot

import (
	"context"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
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
}

// TestUnprovableAndUnsettledBarrierBehaviour verifies:
//   - On SettleUnproven, BOTH ordinary and authoritative captures take zero
//     timed waits, verify admitted content directly with a confirming survey
//     (catching delayed creates, renames, and same-size restored-mtime edits),
//     never promote an untrusted delta baseline, and degrade to CaptureObserved
//     on a continuously changing tree.
//   - On SettleUnsettled (blocked observer delivery), both ordinary and
//     authoritative captures publish CaptureObserved, never CaptureExact.
func TestUnprovableAndUnsettledBarrierBehaviour(t *testing.T) {
	for _, authoritative := range []bool{false, true} {
		t.Run(fmt.Sprintf("unproven settle=%v verifies content directly without timed wait", authoritative), func(t *testing.T) {
			repochangetest.DisableSentinel(t)
			store := openSnapshotStore(t)
			root := t.TempDir()
			writeSource(t, root, "a.go", "package a // v1\n")
			writeSource(t, root, "rename_src.go", "package r // src\n")
			coverRoot(t, root)

			initial, err := store.Ensure(t.Context(), Request{Roots: []Root{{Path: root}}, Settle: authoritative})
			testutil.FailErr(t, "initial Ensure", err)
			if initial.Quality != CaptureExact {
				t.Fatalf("initial quality = %q, want exact", initial.Quality)
			}

			// Hold debounce so edits are not delivered while testing unproven fallback.
			restoreDebounce := repochange.UseDebounce(t.Context(), 10*time.Second)
			t.Cleanup(restoreDebounce)

			surveys := surveyCount(t, store)

			// Exercise same-size edit with restored mtime, rename, and delayed create.
			aPath := filepath.Join(root, "a.go")
			beforeInfo, err := os.Stat(aPath)
			testutil.FailErr(t, "stat a.go", err)
			writeSource(t, root, "a.go", "package a // v2\n")
			testutil.FailErr(t, "restore a.go mtime", os.Chtimes(aPath, beforeInfo.ModTime(), beforeInfo.ModTime()))
			movedPath := filepath.Join(root, "moved", "rename_dst.go")
			testutil.FailErr(t, "mkdir moved", os.MkdirAll(filepath.Dir(movedPath), 0o755))
			testutil.FailErr(t, "rename file", os.Rename(filepath.Join(root, "rename_src.go"), movedPath))
			writeSource(t, root, "created.go", "package c\n")

			snap, err := store.Ensure(t.Context(), Request{Roots: []Root{{Path: root}}, Settle: authoritative})
			testutil.FailErr(t, "Ensure under unproven barrier", err)
			if snap.Quality != CaptureExact {
				t.Fatalf("quality = %q, want exact", snap.Quality)
			}
			if got := surveys(); got < 2 {
				t.Fatalf("surveys = %d, want >= 2 (direct content survey + confirming survey)", got)
			}
			got := snapshotContentHashes(t, store, snap)
			want := diskContentHashes(t, root)
			if len(got) != len(want) {
				t.Fatalf("file count = %d, want %d\ngot=%v\nwant=%v", len(got), len(want), got, want)
			}
			for path, wantHash := range want {
				if got[path] != wantHash {
					t.Fatalf("path %q hash = %q, want %q", path, got[path], wantHash)
				}
			}

			// The unproven fallback must not promote an untrusted delta baseline:
			// a subsequent quiet Ensure must resurvey rather than trusting deltas.
			store.watcher.settle = func(context.Context, string, time.Duration) repochange.SettleStatus {
				return repochange.SettleQuiet
			}
			afterSurveys := surveyCount(t, store)
			next, err := store.Ensure(t.Context(), Request{Roots: []Root{{Path: root}}, Settle: authoritative})
			testutil.FailErr(t, "Ensure after unproven fallback", err)
			if next.Quality != CaptureExact {
				t.Fatalf("next quality = %q, want exact", next.Quality)
			}
			if got := afterSurveys(); got == 0 {
				t.Fatal("unproven fallback promoted an untrusted delta baseline")
			}
		})
	}

	t.Run("unproven barrier publishes observed quality on a continuously changing tree", func(t *testing.T) {
		store := openSnapshotStore(t)
		root := t.TempDir()
		writeSource(t, root, "a.go", "package a // v0\n")
		coverRoot(t, root)

		store.watcher.settle = func(context.Context, string, time.Duration) repochange.SettleStatus {
			return repochange.SettleUnproven
		}
		var step atomic.Int64
		store.onSurvey = func(string) {
			n := step.Add(1)
			writeSource(t, root, "a.go", fmt.Sprintf("package a // moving-%d\n", n))
		}
		snap, err := store.Ensure(t.Context(), Request{Roots: []Root{{Path: root}}})
		testutil.FailErr(t, "Ensure on changing tree under unproven barrier", err)
		if snap.Quality != CaptureObserved {
			t.Fatalf("changing tree quality = %q, want %q", snap.Quality, CaptureObserved)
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
			for _, verify := range []Verify{VerifyStat, VerifyContent} {
				entered, release := repochangetest.HoldDeliverySynced(t, root)

				writeSource(t, root, "a.go", fmt.Sprintf("package a // settle=%v verify=%s\n", authoritative, verify))
				repochange.NotifyWorktreeDebounced(t.Context(), root, []string{"a.go"}, repochange.SourceWatcher)
				repochangetest.AwaitDeliveryHeld(t, entered, release)
				snap, err := store.Ensure(t.Context(), Request{Roots: []Root{{Path: root}}, Settle: authoritative, Verify: verify})
				release()
				// Drain any trailing event before next subcase.
				repochange.SettleRootStatus(t.Context(), root, 2*time.Second)

				testutil.FailErr(t, fmt.Sprintf("Ensure(Settle=%v Verify=%s)", authoritative, verify), err)
				if snap.Quality != CaptureObserved {
					t.Fatalf("Settle=%v Verify=%s: quality = %q, want %q (never exact when unsettled)", authoritative, verify, snap.Quality, CaptureObserved)
				}
			}
		}
	})
}

func TestUnprovenExplicitVerifyContentAndUnwatchedDirectReads(t *testing.T) {
	t.Run("explicit VerifyContent under unproven barrier confirms, degrades on mutation, and never promotes delta baseline", func(t *testing.T) {
		store := openSnapshotStore(t)
		root := t.TempDir()
		writeSource(t, root, "a.go", "package a // v0\n")
		coverRoot(t, root)

		store.watcher.settle = func(context.Context, string, time.Duration) repochange.SettleStatus {
			return repochange.SettleUnproven
		}

		// 1. Stable tree: explicit VerifyContent must still run a confirming survey.
		surveys := surveyCount(t, store)
		stable, err := store.Ensure(t.Context(), Request{Roots: []Root{{Path: root}}, Verify: VerifyContent})
		testutil.FailErr(t, "stable explicit VerifyContent", err)
		if stable.Quality != CaptureExact {
			t.Fatalf("stable VerifyContent quality = %q, want exact", stable.Quality)
		}
		if got := surveys(); got < 2 {
			t.Fatalf("stable VerifyContent surveys = %d, want >= 2 (initial + confirming)", got)
		}

		// 2. Non-promotion: a subsequent quiet Ensure must resurvey rather than trusting deltas.
		store.watcher.settle = func(context.Context, string, time.Duration) repochange.SettleStatus {
			return repochange.SettleQuiet
		}
		afterSurveys := surveyCount(t, store)
		next, err := store.Ensure(t.Context(), Request{Roots: []Root{{Path: root}}})
		testutil.FailErr(t, "Ensure after explicit VerifyContent on unproven barrier", err)
		if next.Quality != CaptureExact {
			t.Fatalf("next quality = %q, want exact", next.Quality)
		}
		if got := afterSurveys(); got == 0 {
			t.Fatal("explicit VerifyContent on unproven barrier promoted a trusted delta baseline")
		}

		// 3. Continuous mutation: explicit VerifyContent must degrade to CaptureObserved.
		store.watcher.settle = func(context.Context, string, time.Duration) repochange.SettleStatus {
			return repochange.SettleUnproven
		}
		var step atomic.Int64
		store.onSurvey = func(string) {
			n := step.Add(1)
			writeSource(t, root, "a.go", fmt.Sprintf("package a // mutating-%d\n", n))
		}
		moving, err := store.Ensure(t.Context(), Request{Roots: []Root{{Path: root}}, Verify: VerifyContent})
		testutil.FailErr(t, "moving explicit VerifyContent", err)
		if moving.Quality != CaptureObserved {
			t.Fatalf("moving VerifyContent quality = %q, want %q", moving.Quality, CaptureObserved)
		}
	})

	t.Run("unwatched root permits independent direct reads without promoting delta baseline", func(t *testing.T) {
		store := openSnapshotStore(t)
		root := t.TempDir()
		writeSource(t, root, "direct.go", "package direct\n")

		for _, verify := range []Verify{VerifyStat, VerifyContent} {
			surveys := surveyCount(t, store)
			snap, err := store.Ensure(t.Context(), Request{Roots: []Root{{Path: root}}, Verify: verify})
			testutil.FailErr(t, fmt.Sprintf("unwatched Ensure(%s)", verify), err)
			if snap.Quality != CaptureExact {
				t.Fatalf("unwatched Ensure(%s) quality = %q, want exact", verify, snap.Quality)
			}
			if got := surveys(); got < 2 {
				t.Fatalf("unwatched Ensure(%s) surveys = %d, want >= 2 (direct + confirming)", verify, got)
			}
		}

		// Seed a quiet watched head, then run an explicit Unwatched capture after
		// writing a new file; the watched head must remain unchanged.
		watchedRoot := t.TempDir()
		coverControlledRoots(t, watchedRoot)
		writeSource(t, watchedRoot, "watched.go", "package watched\n")
		watchedReq := Request{Roots: []Root{{Path: watchedRoot}}}
		watchedSnap, err := store.Ensure(t.Context(), watchedReq)
		testutil.FailErr(t, "seed watched head", err)
		headBefore, err := store.queries.GetSourceSnapshotHeadID(t.Context(), rootsKey(watchedReq.Roots))
		testutil.FailErr(t, "head before unwatched", err)
		if headBefore != watchedSnap.ID {
			t.Fatalf("head before = %s, want %s", headBefore, watchedSnap.ID)
		}

		writeSource(t, watchedRoot, "unwatched_only.go", "package extra\n")
		unwatchedSnap, err := store.Ensure(t.Context(), Request{Roots: []Root{{Path: watchedRoot}}, Unwatched: true})
		testutil.FailErr(t, "explicit unwatched capture", err)
		if _, ok, err := store.Lookup(t.Context(), unwatchedSnap.ID, watchedRoot, "unwatched_only.go"); err != nil || !ok {
			t.Fatalf("unwatched capture missing new file: ok=%v err=%v", ok, err)
		}
		headAfter, err := store.queries.GetSourceSnapshotHeadID(t.Context(), rootsKey(watchedReq.Roots))
		testutil.FailErr(t, "head after unwatched", err)
		if headAfter != watchedSnap.ID {
			t.Fatalf("unwatched capture overwrote watched head: got %s, want %s", headAfter, watchedSnap.ID)
		}
	})
}

// TestUnprovenDirectPathMeasuredCost measures and logs honest survey counts and
// wall-clock durations for no-change and one-edit captures on 500-file and
// repository-sized (2,000-file) trees.
func TestUnprovenDirectPathMeasuredCost(t *testing.T) {
	for _, fileCount := range []int{500, 2000} {
		t.Run(fmt.Sprintf("%d_files", fileCount), func(t *testing.T) {
			store := openSnapshotStore(t)
			root := t.TempDir()
			for i := range fileCount {
				writeSource(t, root, fmt.Sprintf("pkg_%02d/file_%04d.go", i%40, i), fmt.Sprintf("package pkg%02d\n// file %d\n", i%40, i))
			}
			coverRoot(t, root)

			initial, err := store.Ensure(t.Context(), Request{Roots: []Root{{Path: root}}})
			testutil.FailErr(t, "initial Ensure", err)
			if initial.Quality != CaptureExact || initial.FileCount != fileCount {
				t.Fatalf("initial = (quality=%q files=%d), want (exact, %d)", initial.Quality, initial.FileCount, fileCount)
			}

			noChangeSurveys := surveyCount(t, store)
			t0 := time.Now()
			same, err := store.Ensure(t.Context(), Request{Roots: []Root{{Path: root}}})
			noChangeDur := time.Since(t0)
			testutil.FailErr(t, "no-change Ensure", err)
			if same.Quality != CaptureExact || same.MerkleSHA256 != initial.MerkleSHA256 {
				t.Fatalf("no-change = (quality=%q merkle=%q), want exact matching initial", same.Quality, same.MerkleSHA256)
			}

			writeSource(t, root, "pkg_00/file_0000.go", "package pkg00\n// edited\n")
			oneEditSurveys := surveyCount(t, store)
			t1 := time.Now()
			edited, err := store.Ensure(t.Context(), Request{Roots: []Root{{Path: root}}})
			oneEditDur := time.Since(t1)
			testutil.FailErr(t, "one-edit Ensure", err)
			if edited.Quality != CaptureExact || edited.MerkleSHA256 == initial.MerkleSHA256 {
				t.Fatalf("one-edit = (quality=%q merkle=%q), want exact new merkle", edited.Quality, edited.MerkleSHA256)
			}
			t.Logf("%d-file tree (ordered=%v): no_change=%v (surveys=%d) one_edit=%v (surveys=%d)",
				fileCount, repochange.PlatformBarrierOrdered, noChangeDur, noChangeSurveys(), oneEditDur, oneEditSurveys())
		})
	}
}
