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
