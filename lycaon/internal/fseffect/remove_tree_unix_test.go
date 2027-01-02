//go:build darwin || linux

package fseffect

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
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
	if _, err := Remove(RemoveRequest{Location: Location{Root: root, Rel: "result"}, Kind: RemoveFile}); err == nil {
		t.Fatal("accepted pipe as file")
	}
	after, err := os.Lstat(path)
	testutil.FailErr(t, "inspect restored pipe", err)
	if !os.SameFile(before, after) {
		t.Fatal("replacement pipe changed")
	}
}

func TestPlannedRegularRemovalRestoresPipeWithoutAWriter(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "result")
	testutil.FailErr(t, "create replacement pipe", unix.Mkfifo(path, 0600))
	before, err := os.Lstat(path)
	testutil.FailErr(t, "observe pipe", err)
	dir, err := os.Open(root)
	testutil.FailErr(t, "open parent", err)
	defer func() { _ = dir.Close() }()

	var removal TreeRemoval
	entry := TreeEntry{Rel: "result", Kind: "file", Mode: 0o600}
	err = removal.removePlannedRegular(&openedParent{fd: int(dir.Fd()), name: "result"}, "", "result", entry)
	if !errors.Is(err, ErrPostcondition) {
		t.Fatalf("removePlannedRegular on pipe = %v, want ErrPostcondition", err)
	}
	after, err := os.Lstat(path)
	testutil.FailErr(t, "inspect restored pipe", err)
	if !os.SameFile(before, after) {
		t.Fatal("replacement pipe changed")
	}
}

func TestTreeRemovalBeforeFirstUnlinkWithoutEntries(t *testing.T) {
	t.Run("directory with child file", func(t *testing.T) {
		dir := t.TempDir()
		child := filepath.Join(dir, "keep.txt")
		testutil.FailErr(t, "seed child file", os.WriteFile(child, []byte("precious"), 0o600))
		id, err := fspath.EntryIdentity(dir)
		testutil.FailErr(t, "identify dir", err)
		refused := errors.New("copy not proven")
		calls := 0
		r := TreeRemoval{
			BeforeFirstUnlink: func() error {
				calls++
				if _, statErr := os.Lstat(child); statErr != nil {
					t.Errorf("child already deleted before hook ran: %v", statErr)
				}
				return refused
			},
		}
		err = r.Remove(PathLocation(dir), id)
		if !errors.Is(err, refused) {
			t.Fatalf("Remove = %v, want %v", err, refused)
		}
		if calls != 1 {
			t.Fatalf("BeforeFirstUnlink calls = %d, want 1", calls)
		}
		if body, readErr := os.ReadFile(child); readErr != nil || string(body) != "precious" {
			t.Fatalf("child after refused removal = %q, %v", body, readErr)
		}
	})

	t.Run("root leaf file", func(t *testing.T) {
		root := t.TempDir()
		leaf := filepath.Join(root, "leaf.txt")
		testutil.FailErr(t, "seed leaf", os.WriteFile(leaf, []byte("precious"), 0o600))
		id, err := fspath.EntryIdentity(leaf)
		testutil.FailErr(t, "identify leaf", err)
		refused := errors.New("copy not proven")
		calls := 0
		r := TreeRemoval{
			BeforeFirstUnlink: func() error {
				calls++
				return refused
			},
		}
		err = r.Remove(Location{Root: root, Rel: "leaf.txt"}, id)
		if !errors.Is(err, refused) {
			t.Fatalf("Remove = %v, want %v", err, refused)
		}
		if calls != 1 {
			t.Fatalf("BeforeFirstUnlink calls = %d, want 1", calls)
		}
		if body, readErr := os.ReadFile(leaf); readErr != nil || string(body) != "precious" {
			t.Fatalf("leaf after refused removal = %q, %v", body, readErr)
		}
	})
}

func TestRescueUnlinkedFile(t *testing.T) {
	openUnlinked := func(t *testing.T, dir, content string) (*os.File, *os.File) {
		t.Helper()
		parent, err := os.Open(dir)
		testutil.FailErr(t, "open parent dir", err)
		t.Cleanup(func() { _ = parent.Close() })
		seed := filepath.Join(dir, "seed.tmp")
		testutil.FailErr(t, "write seed", os.WriteFile(seed, []byte(content), 0o600))
		held, err := os.Open(seed)
		testutil.FailErr(t, "open seed", err)
		t.Cleanup(func() { _ = held.Close() })
		testutil.FailErr(t, "unlink seed", os.Remove(seed))
		return parent, held
	}

	t.Run("old_name_free", func(t *testing.T) {
		dir := t.TempDir()
		parent, held := openUnlinked(t, dir, "late-bytes")
		err := rescueUnlinkedFile(int(parent.Fd()), "target.txt", held, 0o600)
		if err == nil || !strings.Contains(err.Error(), "target.txt") {
			t.Fatalf("rescueUnlinkedFile = %v, want error naming saved path target.txt", err)
		}
		got, readErr := os.ReadFile(filepath.Join(dir, "target.txt"))
		testutil.FailErr(t, "read rescued target", readErr)
		if string(got) != "late-bytes" {
			t.Fatalf("rescued target = %q, want late-bytes", got)
		}
		leftovers, globErr := filepath.Glob(filepath.Join(dir, ".paintedwolf-remove-*"))
		testutil.FailErr(t, "glob leftovers", globErr)
		if len(leftovers) != 0 {
			t.Fatalf("unexpected temp files left behind: %v", leftovers)
		}
	})

	t.Run("old_name_taken", func(t *testing.T) {
		dir := t.TempDir()
		parent, held := openUnlinked(t, dir, "late-bytes")
		testutil.FailErr(t, "create occupant", os.WriteFile(filepath.Join(dir, "target.txt"), []byte("occupant"), 0o600))
		err := rescueUnlinkedFile(int(parent.Fd()), "target.txt", held, 0o600)
		if err == nil {
			t.Fatal("rescueUnlinkedFile returned nil when target was occupied")
		}
		gotOccupant, readErr := os.ReadFile(filepath.Join(dir, "target.txt"))
		testutil.FailErr(t, "read occupant", readErr)
		if string(gotOccupant) != "occupant" {
			t.Fatalf("occupant overwritten: got %q, want occupant", gotOccupant)
		}
		saved, globErr := filepath.Glob(filepath.Join(dir, ".paintedwolf-remove-*"))
		testutil.FailErr(t, "glob saved rescue", globErr)
		if len(saved) != 1 {
			t.Fatalf("expected 1 rescued file under unused name, got %v (err=%v)", saved, err)
		}
		if !strings.Contains(err.Error(), filepath.Base(saved[0])) {
			t.Fatalf("error %q does not name saved copy %q", err.Error(), filepath.Base(saved[0]))
		}
		gotRescued, readErr := os.ReadFile(saved[0])
		testutil.FailErr(t, "read rescued copy", readErr)
		if string(gotRescued) != "late-bytes" {
			t.Fatalf("rescued copy = %q, want late-bytes", gotRescued)
		}
	})

	t.Run("copy_fails", func(t *testing.T) {
		dir := t.TempDir()
		parent, err := os.Open(dir)
		testutil.FailErr(t, "open parent dir", err)
		t.Cleanup(func() { _ = parent.Close() })
		seed := filepath.Join(dir, "unreadable.tmp")
		writeOnly, err := os.OpenFile(seed, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		testutil.FailErr(t, "open write-only seed", err)
		t.Cleanup(func() { _ = writeOnly.Close() })
		testutil.FailErr(t, "unlink seed", os.Remove(seed))

		err = rescueUnlinkedFile(int(parent.Fd()), "target.txt", writeOnly, 0o600)
		if err == nil {
			t.Fatal("rescueUnlinkedFile succeeded on unreadable source")
		}
		if _, statErr := os.Lstat(filepath.Join(dir, "target.txt")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("half file left under real name target.txt: statErr=%v", statErr)
		}
		leftovers, globErr := filepath.Glob(filepath.Join(dir, ".paintedwolf-remove-*"))
		testutil.FailErr(t, "glob partial files", globErr)
		if len(leftovers) != 0 {
			t.Fatalf("partial temp file left behind after copy failure: %v", leftovers)
		}
	})
}

func TestTreeRemovalRecoversReadOnlyFolderStoppedAfterChmod(t *testing.T) {
	if target := os.Getenv("PW_STOP_AFTER_FCHMOD_DIR"); target != "" {
		modeVal, err := strconv.ParseUint(os.Getenv("PW_STOP_AFTER_FCHMOD_MODE"), 8, 32)
		if err != nil {
			t.Fatalf("parse mode: %v", err)
		}
		r := TreeRemoval{
			Entries: map[string]TreeEntry{
				".": {Rel: ".", Kind: "dir", Mode: os.FileMode(modeVal)},
			},
			BeforeFirstUnlink: func() error {
				os.Exit(42)
				return nil
			},
		}
		if err := r.Remove(PathLocation(target), os.Getenv("PW_STOP_AFTER_FCHMOD_ID")); err != nil {
			t.Fatalf("helper remove failed before stop: %v", err)
		}
		t.Fatal("helper did not stop at BeforeFirstUnlink")
	}

	for _, recorded := range []os.FileMode{0o500, 0o555} {
		t.Run(fmt.Sprintf("%04o", recorded), func(t *testing.T) {
			parent := t.TempDir()
			dir := filepath.Join(parent, "readonly")
			testutil.FailErr(t, "mkdir", os.Mkdir(dir, 0o700))
			testutil.FailErr(t, "chmod readonly", os.Chmod(dir, recorded))
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

			id, err := fspath.EntryIdentity(dir)
			testutil.FailErr(t, "identify", err)

			cmd := exec.Command(os.Args[0], "-test.run=^TestTreeRemovalRecoversReadOnlyFolderStoppedAfterChmod$")
			cmd.Env = append(os.Environ(),
				"PW_STOP_AFTER_FCHMOD_DIR="+dir,
				"PW_STOP_AFTER_FCHMOD_ID="+id,
				fmt.Sprintf("PW_STOP_AFTER_FCHMOD_MODE=%o", recorded),
			)
			out, runErr := cmd.CombinedOutput()
			var exitErr *exec.ExitError
			if !errors.As(runErr, &exitErr) || exitErr.ExitCode() != 42 {
				t.Fatalf("helper exit = %v, want 42\n%s", runErr, out)
			}

			info, err := os.Lstat(dir)
			testutil.FailErr(t, "stat after stop", err)
			if got := info.Mode().Perm(); got != recorded|0o700 {
				t.Fatalf("mode after stop = %04o, want %04o", got, recorded|0o700)
			}

			// A different unexpected mode still fails postcondition.
			testutil.FailErr(t, "chmod unexpected", os.Chmod(dir, 0o777))
			entries := map[string]TreeEntry{".": {Rel: ".", Kind: "dir", Mode: recorded}}
			if err := (TreeRemoval{Entries: entries}).Remove(PathLocation(dir), id); !errors.Is(err, ErrPostcondition) {
				t.Fatalf("unexpected mode 0777 err = %v, want ErrPostcondition", err)
			}

			// Restore the stopped state (recorded|0o700) and verify recovery finishes removal.
			testutil.FailErr(t, "restore stopped mode", os.Chmod(dir, recorded|0o700))
			testutil.FailErr(t, "recover removal", (TreeRemoval{Entries: entries}).Remove(PathLocation(dir), id))
			if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("folder still exists after recovery: %v", err)
			}
		})
	}
}
