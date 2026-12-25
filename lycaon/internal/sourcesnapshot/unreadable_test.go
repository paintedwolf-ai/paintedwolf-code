package sourcesnapshot

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Whatever cannot be read is named, costs the observation of nothing else, and
// is observed again once it can be read.
func TestWhatCannotBeReadHidesOnlyItself(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	for _, locked := range []string{"locked.txt", "dir/locked.txt", "dir"} {
		for _, verify := range []Verify{VerifyStat, VerifyContent, VerifyContentOnLag} {
			for _, captured := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s %s captured before %t", locked, verify, captured), func(t *testing.T) {
					store := openSnapshotStore(t)
					root := t.TempDir()
					coverControlledRoots(t, store, root)
					req := Request{Roots: []Root{{Path: root}}, Verify: verify}
					writeSource(t, root, "locked.txt", "a\n")
					writeSource(t, root, "dir/locked.txt", "b\n")
					writeSource(t, root, "open.txt", "one\n")
					if captured {
						_, err := store.Ensure(t.Context(), req)
						testutil.FailErr(t, "capture the readable tree", err)
					}
					target := filepath.Join(root, filepath.FromSlash(locked))
					info, err := os.Stat(target)
					testutil.FailErr(t, "stat target", err)
					testutil.FailErr(t, "lock target", os.Chmod(target, 0))
					t.Cleanup(func() { _ = os.Chmod(target, info.Mode()) })
					writeSource(t, root, "open.txt", "two\n")
					notifyChange(root, locked, "open.txt")

					hidden, err := store.Ensure(t.Context(), req)
					testutil.FailErr(t, "capture around "+locked, err)
					entry, found, err := store.Lookup(t.Context(), hidden.ID, root, "open.txt")
					testutil.FailErr(t, "look up the readable file", err)
					if !found || entry.Size != int64(len("two\n")) || hidden.Quality == CaptureExact {
						t.Fatalf("snapshot = %+v, readable file = %+v (%t)", hidden, entry, found)
					}
					if gaps := hidden.Unobserved(); len(gaps) != 1 || gaps[0].Path != locked || gaps[0].Reason != sandbox.BoundaryUnreadable {
						t.Fatalf("unobserved = %+v, want only %s", gaps, locked)
					}

					testutil.FailErr(t, "unlock target", os.Chmod(target, info.Mode()))
					notifyChange(root, locked)
					whole, err := store.Ensure(t.Context(), req)
					testutil.FailErr(t, "capture the readable tree again", err)
					if whole.FileCount != 3 || len(whole.Unobserved()) != 0 {
						t.Fatalf("snapshot once readable = %+v, want all three files", whole)
					}
				})
			}
		}
	}
}
