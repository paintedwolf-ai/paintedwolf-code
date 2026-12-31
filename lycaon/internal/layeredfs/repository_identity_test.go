package layeredfs

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestFailedRepositoryRenamePreservesFileIdentities(t *testing.T) {
	for name, replace := range map[string]bool{"new name": false, "replace": true} {
		t.Run(name, func(t *testing.T) {
			f := newLogFixture(t, map[string]string{".git/seed": ""})
			c := f.withGitInPlace(f.open(t))
			src, dst := primary(".git/index.lock"), primary(".git/index")
			write := func(path QualifiedPath, body string) NodeID {
				t.Helper()
				attr, err := c.WriteFile(path, []byte(body), 0o644)
				testutil.FailErr(t, "write "+path.Rel, err)
				return attr.StableID()
			}
			source := write(src, "new")
			var target NodeID
			if replace {
				target = write(dst, "old")
			}

			// Remove the source only after lookup so the host rename itself fails.
			host := filepath.Join(f.trunk, src.Rel)
			c.cfg.FaultHooks = &FaultHooks{NamespacePreCommitHook: func(op string, path QualifiedPath) {
				if op == "rename" && path == src {
					testutil.FailErr(t, "move source aside", os.Rename(host, host+".saved"))
				}
			}}
			err := c.Rename(src, dst)
			var failure *os.LinkError
			if !errors.As(err, &failure) || failure.Old != host || !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("host rename with missing source returned %v", err)
			}
			testutil.FailErr(t, "restore source", os.Rename(host+".saved", host))

			checkIdentity := func(path QualifiedPath, id NodeID) {
				t.Helper()
				got, attr, ok := c.ResolveIdentity(id)
				if !ok || got != path || attr.Nlink != 1 {
					t.Errorf("identity %d for %s resolved to %v with %d links, found %t", id, path.Rel, got, attr.Nlink, ok)
				}
			}
			// Resolve by identity before exit, without refreshing the view from disk.
			checkIdentity(src, source)
			if replace {
				checkIdentity(dst, target)
			}
			exit(c)
			c, _ = f.resume(t)
			f.withGitInPlace(c)
			checkFile := func(path QualifiedPath, id NodeID, want string) {
				t.Helper()
				checkIdentity(path, id)
				if raw, err := c.ReadFile(path); err != nil || string(raw) != want {
					t.Errorf("read %s: %q, %v, want %q", path.Rel, raw, err, want)
				}
			}
			checkFile(src, source, "new")
			if replace {
				checkFile(dst, target, "old")
			} else if _, err := c.Lstat(dst); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("unexpected destination after failed rename: %v", err)
			}

			testutil.FailErr(t, "retry rename", c.Rename(src, dst))
			checkFile(dst, source, "new")
			if _, err := c.Lstat(src); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("unexpected source after successful rename: %v", err)
			}
		})
	}
}

// A protocol client keeps handles to what a worker's Git made. The host takes the repository over
// after every command, and each of those objects stays the one the client knows.
func TestAnObjectStaysItselfWhenTheHostTakesTheRepositoryOver(t *testing.T) {
	const folder, at = ".git/objects", ".git/objects/82"
	write := func(c *Core, name, content string) error {
		_, err := c.WriteFile(primary(name), []byte(content), 0o644)
		return err
	}
	for name, create := range map[string]func(c *Core) error{
		"folder": func(c *Core) error {
			_, err := c.Mkdir(primary(at), 0o755)
			return err
		},
		"file": func(c *Core) error { return write(c, at, "one") },
		"symbolic link": func(c *Core) error {
			_, err := c.Symlink("seed", primary(at))
			return err
		},
		"renamed file": func(c *Core) error {
			if err := write(c, folder+"/temporary", "one"); err != nil {
				return err
			}
			return c.Rename(primary(folder+"/temporary"), primary(at))
		},
		"file with a new name": func(c *Core) error {
			if err := write(c, folder+"/temporary", "one"); err != nil {
				return err
			}
			if _, err := c.Link(primary(folder+"/temporary"), primary(at)); err != nil {
				return err
			}
			return c.Unlink(primary(folder+"/temporary"), false)
		},
		"replaced file": func(c *Core) error {
			if err := write(c, at, "one"); err != nil {
				return err
			}
			if err := write(c, folder+"/temporary", "two"); err != nil {
				return err
			}
			return c.Rename(primary(folder+"/temporary"), primary(at))
		},
		"renamed folder": func(c *Core) error {
			if _, err := c.Mkdir(primary(folder+"/temporary"), 0o755); err != nil {
				return err
			}
			return c.Rename(primary(folder+"/temporary"), primary(at))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newLogFixture(t, map[string]string{folder + "/seed": "seed"})
			c := f.withGitInPlace(f.open(t))
			t.Cleanup(func() { _ = c.ReleaseView() })
			identity := func() NodeID {
				t.Helper()
				attr, err := c.LstatAttrs(primary(at))
				testutil.FailErr(t, "look up", err)
				listed, found, err := c.FindChildByIdentity(primary(folder), attr.StableID())
				testutil.FailErr(t, "list the folder", err)
				if !found || listed != filepath.Base(at) {
					t.Fatalf("the folder lists %q (%t) under the identity of %s", listed, found, at)
				}
				return attr.StableID()
			}
			testutil.FailErr(t, "make the object", create(c))
			// Twice, with a change through the view between: the second takeover starts from the first.
			for range 2 {
				known := identity()
				testutil.FailErr(t, "take the repository over", c.SyncGitOverlayTo("primary", ".", filepath.Join(f.trunk, ".git")))
				if got := identity(); got != known {
					t.Fatalf("known as %d, now %d", known, got)
				}
				attr, err := c.LstatAttrs(primary(at))
				testutil.FailErr(t, "look up", err)
				if attr.Kind != EntryRegular {
					continue
				}
				held, _, err := c.Open(primary(at), OpenReadWrite, 0o644)
				testutil.FailErr(t, "open", err)
				testutil.FailErr(t, "close", c.CloseHandle(held))
				if got := identity(); got != known {
					t.Fatalf("known as %d, now %d after opening it", known, got)
				}
			}
			// What takes the name later is another object.
			known := identity()
			attr, err := c.LstatAttrs(primary(at))
			testutil.FailErr(t, "look up", err)
			host := filepath.Join(f.trunk, filepath.FromSlash(at))
			if attr.Kind == EntryRegular {
				// A file still open keeps its inode, so the new one cannot get it.
				held, err := os.Open(host)
				testutil.FailErr(t, "hold the old file", err)
				defer func() { _ = held.Close() }()
			}
			testutil.FailErr(t, "remove", c.Unlink(primary(at), attr.Kind == EntryDirectory))
			testutil.FailErr(t, "write another", write(c, at, "another"))
			if got := identity(); got == known {
				t.Fatalf("a new object took over the identity %d", known)
			}
			if _, err := os.Lstat(host); err != nil {
				t.Fatalf("the object is not in the repository: %v", err)
			}
		})
	}
}

func TestReplacedOpenGitFileKeepsNewFileDirtyOnClose(t *testing.T) {
	f := newLogFixture(t, map[string]string{".git/seed": ""})
	c := f.withGitInPlace(f.open(t))
	t.Cleanup(func() { _ = c.ReleaseView() })

	src, dst := primary(".git/index.lock"), primary(".git/index")
	_, err := c.WriteFile(dst, []byte("old-index"), 0o644)
	testutil.FailErr(t, "write old index", err)
	_, err = c.WriteFile(src, []byte("new-index"), 0o644)
	testutil.FailErr(t, "write new index", err)

	oldHandle, _, err := c.Open(dst, OpenReadOnly, 0)
	testutil.FailErr(t, "open old index", err)

	testutil.FailErr(t, "replace open index by rename", c.Rename(src, dst))

	buf := make([]byte, 32)
	n, err := c.ReadHandle(oldHandle, buf, 0)
	testutil.FailErr(t, "read old handle after rename", err)
	if string(buf[:n]) != "old-index" {
		t.Fatalf("old handle read %q, want %q", buf[:n], "old-index")
	}

	testutil.FailErr(t, "close old handle", c.CloseHandle(oldHandle))

	dstHost := filepath.Join(f.trunk, dst.Rel)
	c.mu.Lock()
	_, dirty := c.state.dirtyBackingFiles[dstHost]
	c.mu.Unlock()
	if !dirty {
		t.Fatalf("new file %q was removed from dirtyBackingFiles when replaced handle closed", dstHost)
	}
	if raw, err := c.ReadFile(dst); err != nil || string(raw) != "new-index" {
		t.Fatalf("read new index = %q, %v, want %q", raw, err, "new-index")
	}
}
