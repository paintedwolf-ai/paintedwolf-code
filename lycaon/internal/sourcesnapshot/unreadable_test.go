package sourcesnapshot

import (
	"fmt"
	"os"
	"path"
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
					current, err := store.IsCurrent(t.Context(), hidden.ID)
					testutil.FailErr(t, "compare while locked", err)
					if !current {
						t.Fatalf("generation around %s is not current, and nothing changed", locked)
					}

					testutil.FailErr(t, "unlock target", os.Chmod(target, info.Mode()))
					current, err = store.IsCurrent(t.Context(), hidden.ID)
					testutil.FailErr(t, "compare once readable", err)
					if current {
						t.Fatalf("generation that left out %s is still current, and it can be read", locked)
					}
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

// A folder whose ignore rules cannot be read is left out whole, because nobody
// knows which of its files they exclude.
func TestUnreadIgnoreRulesLeaveTheirFolderOut(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	for _, rules := range []string{".gitignore", ".ignore", "dir/.gitignore", "dir/.ignore"} {
		for _, verify := range []Verify{VerifyStat, VerifyContent, VerifyContentOnLag} {
			for _, captured := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s %s captured before %t", rules, verify, captured), func(t *testing.T) {
					store := openSnapshotStore(t)
					root := t.TempDir()
					coverControlledRoots(t, store, root)
					req := Request{Roots: []Root{{Path: root}}, Verify: verify}
					writeSource(t, root, rules, "secret.txt\n")
					writeSource(t, root, "dir/secret.txt", "a\n")
					writeSource(t, root, "dir/deep/open.txt", "b\n")
					writeSource(t, root, "open.txt", "c\n")
					if captured {
						_, err := store.Ensure(t.Context(), req)
						testutil.FailErr(t, "capture the readable tree", err)
					}
					folder, readable := path.Dir(rules), 0
					if folder != "." {
						readable = 1
					}
					file := filepath.Join(root, filepath.FromSlash(rules))
					testutil.FailErr(t, "lock the rules", os.Chmod(file, 0))
					t.Cleanup(func() { _ = os.Chmod(file, 0o644) })
					notifyChange(root, rules)
					for _, changed := range []string{"", "dir/deep/open.txt", "dir/secret.txt"} {
						if changed != "" {
							writeSource(t, root, changed, "changed\n")
							notifyChange(root, changed)
						}
						hidden, err := store.Ensure(t.Context(), req)
						testutil.FailErr(t, "capture around "+rules, err)
						if gaps := hidden.Unobserved(); hidden.FileCount != readable || len(gaps) != 1 || gaps[0].Path != folder || gaps[0].Reason != sandbox.BoundaryUnreadable {
							t.Fatalf("after %q: snapshot = %+v, want only %s left out", changed, hidden, folder)
						}
					}

					testutil.FailErr(t, "unlock the rules", os.Chmod(file, 0o644))
					notifyChange(root, rules)
					whole, err := store.Ensure(t.Context(), req)
					testutil.FailErr(t, "capture the readable tree again", err)
					_, recorded, err := store.Lookup(t.Context(), whole.ID, root, "dir/secret.txt")
					testutil.FailErr(t, "look up the ignored file", err)
					if recorded || whole.FileCount != 3 || len(whole.Unobserved()) != 0 {
						t.Fatalf("snapshot once readable = %+v, ignored file recorded %t", whole, recorded)
					}
				})
			}
		}
	}
}

// What a generation left out belongs to it alone: the same content seen with
// other gaps is another generation.
func TestAGenerationKeepsOnlyItsOwnBoundaries(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	store := openSnapshotStore(t)
	root := t.TempDir()
	coverControlledRoots(t, store, root)
	req := Request{Roots: []Root{{Path: root}}, Verify: VerifyContent}
	writeSource(t, root, "open.txt", "one\n")
	writeSource(t, root, "locked.txt", "a\n")
	locked := filepath.Join(root, "locked.txt")
	testutil.FailErr(t, "lock", os.Chmod(locked, 0))
	notifyChange(root, "locked.txt")
	hidden, err := store.Ensure(t.Context(), req)
	testutil.FailErr(t, "capture around the locked file", err)
	testutil.FailErr(t, "remove", os.Remove(locked))
	notifyChange(root, "locked.txt")
	whole, err := store.Ensure(t.Context(), req)
	testutil.FailErr(t, "capture without the file", err)
	if whole.MerkleSHA256 != hidden.MerkleSHA256 || whole.ID == hidden.ID {
		t.Fatalf("generations = %+v and %+v, want equal content in two of them", hidden, whole)
	}
	for id, want := range map[string]int{hidden.ID: 1, whole.ID: 0} {
		stored, err := store.Get(t.Context(), id)
		testutil.FailErr(t, "load", err)
		if len(stored.Unobserved()) != want {
			t.Fatalf("stored generation = %+v, want %d gaps", stored, want)
		}
	}
}
