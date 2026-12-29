//go:build darwin || linux

package fseffect

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
	"golang.org/x/sys/unix"
)

func removalFixture(t *testing.T) (TreeRemoval, string, string) {
	t.Helper()
	dir := t.TempDir()
	testutil.FailErr(t, "set root mode", os.Chmod(dir, 0o700))
	body := []byte("mine")
	testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(dir, "item"), body, 0o600))
	id, err := fspath.EntryIdentity(dir)
	testutil.FailErr(t, "identify folder", err)
	return TreeRemoval{Nonce: "test", Entries: map[string]TreeEntry{
		".":    {Rel: ".", Kind: "dir", Mode: 0o700},
		"item": {Rel: "item", Kind: "file", Mode: 0o600, Size: int64(len(body)), SHA256: fmt.Sprintf("%x", sha256.Sum256(body))},
	}}, dir, id
}

func TestRemovalAtFirstUnlink(t *testing.T) {
	for _, change := range []string{"refused", "replaced", "edited", "unchanged"} {
		t.Run(change, func(t *testing.T) {
			r, dir, id := removalFixture(t)
			held := filepath.Join(dir, r.Entries["item"].RemovalPath(r.Nonce))
			calls := 0
			refused := errors.New("other folder gone")
			r.BeforeFirstUnlink = func() error {
				calls++
				data, err := os.ReadFile(held)
				if err != nil || string(data) != "mine" {
					t.Fatalf("expected staged bytes before unlink, got %q, %v", data, err)
				}
				switch change {
				case "refused":
					return refused
				case "replaced":
					testutil.FailErr(t, "move verified entry", os.Rename(held, held+".aside"))
					testutil.FailErr(t, "replace entry", os.WriteFile(held, []byte("late"), 0o600))
				case "edited":
					testutil.FailErr(t, "edit entry", os.WriteFile(held, []byte("changed"), 0o600))
				}
				return nil
			}
			err := r.Remove(PathLocation(dir), id)
			if calls != 1 {
				t.Fatalf("proof called %d times, removal returned %v", calls, err)
			}
			if change == "unchanged" {
				testutil.FailErr(t, "remove verified tree", err)
				if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("removed tree stat = %v", err)
				}
				return
			}
			want := ErrPostcondition
			if change == "refused" {
				want = refused
			}
			if !errors.Is(err, want) {
				t.Fatalf("removal returned %v, want %v", err, want)
			}
			data, err := os.ReadFile(filepath.Join(dir, "item"))
			testutil.FailErr(t, "read restored entry", err)
			if string(data) != map[string]string{"refused": "mine", "replaced": "late", "edited": "changed"}[change] {
				t.Fatalf("restored unexpected bytes %q", data)
			}
		})
	}
}

func TestTreeRemovalKeepsReplacementAfterIdentityCheck(t *testing.T) {
	for _, link := range []bool{false, true} {
		t.Run(fmt.Sprintf("link=%t", link), func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "selected")
			testutil.FailErr(t, "create selected folder", os.Mkdir(path, 0700))
			id, err := fspath.EntryIdentity(path)
			testutil.FailErr(t, "observe selected folder", err)
			dir, err := os.Open(root)
			testutil.FailErr(t, "open parent", err)
			defer dir.Close()
			testutil.FailErr(t, "move selected folder", os.Rename(path, path+".saved"))
			if link {
				testutil.FailErr(t, "install replacement link", os.Symlink("selected.saved", path))
			} else {
				testutil.FailErr(t, "install replacement file", os.WriteFile(path, []byte("replacement"), 0600))
			}
			replacement, err := fspath.EntryIdentity(path)
			testutil.FailErr(t, "observe replacement", err)
			var removal TreeRemoval
			if err := removal.removeAt(int(dir.Fd()), "selected", ".", id); !errors.Is(err, ErrPostcondition) {
				t.Errorf("remove after replacement = %v", err)
			}
			after, err := fspath.EntryIdentity(path)
			testutil.FailErr(t, "check replacement", err)
			if after != replacement {
				t.Fatalf("replacement changed from %q to %q", replacement, after)
			}
			testutil.FailErr(t, "remove explicitly selected leaf", RemoveTreeGuarded(Location{Root: root, Rel: "selected"}, replacement))
			if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("selected leaf after removal: %v", err)
			}
		})
	}
}

func TestFileRemovalRestoresPipeWithoutAWriter(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "result")
	testutil.FailErr(t, "create replacement pipe", unix.Mkfifo(path, 0600))
	before, err := os.Lstat(path)
	testutil.FailErr(t, "observe pipe", err)
	if err := Remove(RemoveRequest{Location: Location{Root: root, Rel: "result"}, Kind: RemoveFile}); err == nil {
		t.Fatal("accepted pipe as file")
	}
	after, err := os.Lstat(path)
	testutil.FailErr(t, "inspect restored pipe", err)
	if !os.SameFile(before, after) {
		t.Fatal("replacement pipe changed")
	}
}
