//go:build darwin || linux

package fseffect

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestExchangeReportsSyncFailureWithoutLosingEitherFile(t *testing.T) {
	for _, failAt := range []int{1, 2} {
		t.Run(string(rune('0'+failAt)), func(t *testing.T) {
			root := t.TempDir()
			testutil.FailErr(t, "create candidate directory", os.Mkdir(filepath.Join(root, "work"), 0700))
			for name, body := range map[string]string{"live": "original", "work/candidate": "replacement"} {
				testutil.FailErr(t, "seed exchange entry", os.WriteFile(filepath.Join(root, name), []byte(body), 0600))
			}
			first, err := fspath.EntryIdentity(filepath.Join(root, "live"))
			testutil.FailErr(t, "identify original", err)
			second, err := fspath.EntryIdentity(filepath.Join(root, "work/candidate"))
			testutil.FailErr(t, "identify replacement", err)
			from, err := openParent(Location{Root: root, Rel: "live"}, existingParent, 0)
			testutil.FailErr(t, "hold live parent", err)
			defer from.close()
			to, err := openParent(Location{Root: root, Rel: "work/candidate"}, existingParent, 0)
			testutil.FailErr(t, "hold candidate parent", err)
			defer to.close()
			calls := 0
			syncedFDs := make([]int, 0, 2)
			err = exchangeParents(from, to, func(fd int) error {
				calls++
				syncedFDs = append(syncedFDs, fd)
				if calls == failAt {
					return syscall.EIO
				}
				return syncParentFD(fd)
			})
			if !errors.Is(err, syscall.EIO) || calls != 2 {
				t.Fatalf("sync error=%v calls=%d", err, calls)
			}
			if len(syncedFDs) != 2 || syncedFDs[0] == syncedFDs[1] || syncedFDs[0] != from.fd || syncedFDs[1] != to.fd {
				t.Fatalf("expected both distinct parent folders synced (%d, %d), got %v", from.fd, to.fd, syncedFDs)
			}
			for name, want := range map[string]string{"live": second, "work/candidate": first} {
				got, err := fspath.EntryIdentity(filepath.Join(root, name))
				testutil.FailErr(t, "locate file after sync failure", err)
				if got != want {
					t.Fatalf("%s lost exchanged identity", name)
				}
			}
		})
	}
}

func TestRelocateReportsTheMoveWhenItsSyncFails(t *testing.T) {
	for _, tc := range []struct {
		name, to string
		syncs    int
	}{{"same folder", "moved", 1}, {"other folder", "sub/moved", 2}} {
		for failAt := 1; failAt <= tc.syncs; failAt++ {
			t.Run(tc.name+" sync "+string(rune('0'+failAt)), func(t *testing.T) {
				root := t.TempDir()
				testutil.FailErr(t, "create folder", os.Mkdir(filepath.Join(root, "sub"), 0o700))
				testutil.FailErr(t, "seed entry", os.WriteFile(filepath.Join(root, "entry"), []byte("body"), 0o600))
				identity, err := fspath.EntryIdentity(filepath.Join(root, "entry"))
				testutil.FailErr(t, "identify entry", err)
				calls := 0
				err = relocateEntryWithSync(Location{Root: root, Rel: "entry"}, Location{Root: root, Rel: tc.to}, false, identity, func(fd int) error {
					if calls++; calls == failAt {
						return syscall.EIO
					}
					return syncParentFD(fd)
				})
				var published *PublicationError
				if !errors.Is(err, syscall.EIO) || !errors.As(err, &published) || !published.Publication.Committed() || calls != tc.syncs {
					t.Fatalf("sync failure after the move = %v (%d syncs), want a committed publication error", err, calls)
				}
				moved, err := fspath.EntryIdentity(filepath.Join(root, tc.to))
				testutil.FailErr(t, "find moved entry", err)
				if _, err := os.Lstat(filepath.Join(root, "entry")); moved != identity || !os.IsNotExist(err) {
					t.Fatalf("entry identity %q, source %v; want the moved %q alone", moved, err, identity)
				}
			})
		}
	}
}
