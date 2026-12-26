package sourceledger

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func windowEffects(t *testing.T, store *Store, ctx context.Context, windowID string) map[string]Effect {
	t.Helper()
	out := make(map[string]Effect)
	for _, file := range sessionWalk(t, store, ctx).Files {
		for _, effect := range file.Effects {
			if effect.CommandWindowID == windowID {
				out[effect.Path] = effect
			}
		}
	}
	return out
}

// A path that cannot be read, before a command or after it, is neither changed
// nor gone. The command's other changes are recorded, its coverage names the
// path, and later changes are recorded once the path can be read.
func TestAnUnreadablePathIsNeitherChangedNorGone(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	const file = "dir/secret.txt"
	for _, locked := range []string{file, "dir"} {
		for _, tracked := range []bool{false, true} {
			for _, when := range []string{"before", "during", "only before"} {
				t.Run(fmt.Sprintf("%s tracked %t locked %s", locked, tracked, when), func(t *testing.T) {
					store, ctx, root := openLedgerOnDisk(t)
					insertChat(t, store, ctx, "s1", "")
					writeRootFile(t, root, "open.txt", "one\n")
					if tracked {
						window := openTestWindow(t, store, ctx, root, "write")
						writeRootFile(t, root, file, "a\n")
						deliverWrites(ctx, root, file)
						closeAndSettle(t, ctx, window)
					} else {
						writeRootFile(t, root, file, "a\n")
					}
					target := filepath.Join(root, filepath.FromSlash(locked))
					info, err := os.Stat(target)
					testutil.FailErr(t, "stat target", err)
					lock := func() {
						testutil.FailErr(t, "lock "+locked, os.Chmod(target, 0))
						deliverWrites(ctx, root, locked)
					}
					unlock := func() {
						testutil.FailErr(t, "unlock "+locked, os.Chmod(target, info.Mode()))
						deliverWrites(ctx, root, locked)
					}
					t.Cleanup(func() { _ = os.Chmod(target, info.Mode()) })

					if when != "during" {
						lock()
					}
					window := openTestWindow(t, store, ctx, root, "make")
					writeRootFile(t, root, "open.txt", "two\n")
					deliverWrites(ctx, root, "open.txt")
					switch when {
					case "during":
						lock()
					case "only before":
						unlock()
					}
					closeAndSettle(t, ctx, window)

					effects := windowEffects(t, store, ctx, window.ID)
					if _, recorded := effects["open.txt"]; !recorded || len(effects) != 1 {
						t.Fatalf("recorded = %+v, want only open.txt", effects)
					}
					i := slices.IndexFunc(window.Coverage(), func(f FolderCoverage) bool { return f.RootID == "r1" })
					if i < 0 {
						t.Fatalf("coverage = %+v, want the project", window.Coverage())
					}
					coverage := window.Coverage()[i]
					if coverage.State != api.SourceWindowCoveragePartial ||
						!slices.Contains(coverage.Boundaries, CoverageBoundary{Path: locked, Reason: api.SourceWindowBoundaryUnreadable}) {
						t.Fatalf("coverage = %+v, want %s named as unreadable", coverage, locked)
					}

					if when != "only before" {
						unlock()
					}
					later := openTestWindow(t, store, ctx, root, "edit")
					writeRootFile(t, root, file, "changed\n")
					deliverWrites(ctx, root, file)
					closeAndSettle(t, ctx, later)
					if effect, recorded := windowEffects(t, store, ctx, later.ID)[file]; !recorded || effect.Op != api.SourceChangeOpWrite {
						t.Fatalf("change once readable = %+v (%t), want a write", effect, recorded)
					}
				})
			}
		}
	}
}

// Once an unreadable path is gone, nothing about it is unknown any more, and a
// file created there is recorded even when no readable file changed meanwhile.
func TestAFileCreatedWhereAnUnreadableOneWasIsRecorded(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	for _, locked := range []string{"dir/new.txt", "dir/.gitignore", "dir"} {
		t.Run(locked, func(t *testing.T) {
			store, ctx, root := openLedgerOnDisk(t)
			insertChat(t, store, ctx, "s1", "")
			writeRootFile(t, root, "open.txt", "one\n")
			writeRootFile(t, root, "dir/new.txt", "old\n")
			writeRootFile(t, root, "dir/.gitignore", "other\n")
			target := filepath.Join(root, filepath.FromSlash(locked))
			testutil.FailErr(t, "lock "+locked, os.Chmod(target, 0))
			t.Cleanup(func() { _ = os.Chmod(target, 0o700) })
			deliverWrites(ctx, root, locked)
			forceTestPass(t, store, ctx, root)
			testutil.FailErr(t, "unlock "+locked, os.Chmod(target, 0o700))
			testutil.FailErr(t, "remove the folder", os.RemoveAll(filepath.Join(root, "dir")))
			deliverWrites(ctx, root, "dir")
			forceTestPass(t, store, ctx, root)

			window := openTestWindow(t, store, ctx, root, "make")
			writeRootFile(t, root, "dir/new.txt", "new\n")
			deliverWrites(ctx, root, "dir")
			closeAndSettle(t, ctx, window)
			if effect, recorded := windowEffects(t, store, ctx, window.ID)["dir/new.txt"]; !recorded || effect.Op != api.SourceChangeOpCreate {
				t.Fatalf("the created file = %+v (%t), want a creation", effect, recorded)
			}
		})
	}
}

// A change made while no window may claim it is recorded as an outside change,
// also when its file could not be read for a while; nothing is recorded twice.
func TestAnUnclaimedChangeIsRecordedOnceItsFileCanBeRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	store, ctx, root := openLedgerOnDisk(t)
	for _, file := range []string{"locked.txt", "gone.txt"} {
		writeRootFile(t, root, file, "one\n")
	}
	window, release := programWindow(t, store, ctx, root)
	release()
	awaitIdle(t, window)

	locked := filepath.Join(root, "locked.txt")
	testutil.FailErr(t, "lock", os.Chmod(locked, 0))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o640) })
	testutil.FailErr(t, "remove", os.Remove(filepath.Join(root, "gone.txt")))
	deliverWrites(ctx, root, "locked.txt", "gone.txt")
	forceTestPass(t, store, ctx, root)
	forceTestPass(t, store, ctx, root)
	testutil.FailErr(t, "unlock", os.Chmod(locked, 0o640))
	writeRootFile(t, root, "locked.txt", "two\n")
	deliverWrites(ctx, root, "locked.txt")
	forceTestPass(t, store, ctx, root)

	walk, err := store.Walk.QueryWalk(ctx, "p1", Baseline{}, 200, 0, CommitLens{})
	testutil.FailErr(t, "query walk", err)
	recorded := map[string]int{}
	for _, file := range walk.Files {
		for _, effect := range file.Effects {
			recorded[effect.Path+" "+string(effect.Op)]++
		}
	}
	if len(recorded) != 2 || recorded["locked.txt "+string(api.SourceChangeOpWrite)] != 1 || recorded["gone.txt "+string(api.SourceChangeOpDelete)] != 1 {
		t.Fatalf("recorded = %v, want one write and one deletion", recorded)
	}
	wantOutsideEffect(t, newestEffects(t, store, ctx), "locked.txt")
	closeAndSettle(t, ctx, window)
}
