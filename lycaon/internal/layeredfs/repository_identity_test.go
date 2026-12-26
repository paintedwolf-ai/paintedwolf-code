package layeredfs

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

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
