//go:build darwin || linux

package layeredfs

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// TestNewContentLosesSetuidAndSetgid covers every way a view changes a file's content.
func TestNewContentLosesSetuidAndSetgid(t *testing.T) {
	granted := os.ModeSetuid | os.ModeSetgid
	withHandle := func(flags OpenFlags, use func(*Core, HandleID) error) func(*Core, QualifiedPath, EntryAttr) error {
		return func(c *Core, path QualifiedPath, _ EntryAttr) error {
			handle, _, err := c.Open(path, flags, 0)
			if err != nil {
				return err
			}
			if err := use(c, handle); err != nil {
				return err
			}
			return c.CloseHandle(handle)
		}
	}
	write := func(c *Core, handle HandleID) error {
		_, err := c.WriteHandle(handle, []byte("new"), 0)
		return err
	}
	size := int64(1)
	changes := map[string]func(*Core, QualifiedPath, EntryAttr) error{
		"write":            withHandle(OpenReadWrite, write),
		"append":           withHandle(OpenWriteOnly|OpenAppend, write),
		"open to truncate": withHandle(OpenWriteOnly|OpenTruncate, func(*Core, HandleID) error { return nil }),
		"truncate": func(c *Core, path QualifiedPath, _ EntryAttr) error {
			_, err := c.Truncate(path, size)
			return err
		},
		"set size": func(c *Core, path QualifiedPath, _ EntryAttr) error {
			_, err := c.SetAttr(path, SetAttrRequest{Size: &size})
			return err
		},
		"set size by identity": func(c *Core, _ QualifiedPath, attr EntryAttr) error {
			_, err := c.SetAttrNode(attr.NodeID, attr.Generation, SetAttrRequest{Size: &size})
			return err
		},
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			c, trunk := newIdentityCore(t, map[string]string{"run.sh": "old content"})
			testutil.FailErr(t, "chmod", os.Chmod(filepath.Join(trunk, "run.sh"), 0o755|os.ModeSetuid))
			mode := 0o755 | granted | os.ModeSticky
			attr, err := c.SetAttr(rp("run.sh"), SetAttrRequest{Mode: &mode})
			testutil.FailErr(t, "set mode", err)
			if attr.Mode != mode {
				t.Fatalf("an explicit change set %v, want %v", attr.Mode, mode)
			}
			testutil.FailErr(t, name, change(c, rp("run.sh"), attr))
			attr, err = c.Lstat(rp("run.sh"))
			testutil.FailErr(t, "stat", err)
			if want := mode &^ granted; attr.Mode != want {
				t.Errorf("mode after new content = %v, want %v", attr.Mode, want)
			}
			attr, err = c.SetAttr(rp("run.sh"), SetAttrRequest{Mode: &mode})
			testutil.FailErr(t, "set mode again", err)
			if attr.Mode != mode {
				t.Errorf("an explicit change afterwards set %v, want %v", attr.Mode, mode)
			}
		})
	}
}

func TestStrippedSetuidAndSetgidSurviveResumeAndEmptyTruncate(t *testing.T) {
	granted := os.ModeSetuid | os.ModeSetgid
	mode := 0o755 | granted | os.ModeSticky
	want := mode &^ granted

	t.Run("write handle then resume", func(t *testing.T) {
		f := newLogFixture(t, map[string]string{"run.sh": "old content"})
		c := f.open(t)
		p := QualifiedPath{RootID: "primary", Rel: "run.sh"}
		_, err := c.SetAttr(p, SetAttrRequest{Mode: &mode})
		testutil.FailErr(t, "set mode", err)
		handle, _, err := c.Open(p, OpenReadWrite, 0)
		testutil.FailErr(t, "open", err)
		_, err = c.WriteHandle(handle, []byte("new content"), 0)
		testutil.FailErr(t, "write", err)
		testutil.FailErr(t, "close", c.CloseHandle(handle))

		resumed, _, err := Resume(f.config())
		testutil.FailErr(t, "resume", err)
		attr, err := resumed.Lstat(p)
		testutil.FailErr(t, "lstat after resume", err)
		if attr.Mode != want {
			t.Fatalf("mode after resume = %v, want %v", attr.Mode, want)
		}
	})

	t.Run("open truncate on empty file", func(t *testing.T) {
		c, _ := newIdentityCore(t, map[string]string{"empty.sh": ""})
		_, err := c.SetAttr(rp("empty.sh"), SetAttrRequest{Mode: &mode})
		testutil.FailErr(t, "set mode", err)
		handle, _, err := c.Open(rp("empty.sh"), OpenWriteOnly|OpenTruncate, 0)
		testutil.FailErr(t, "open truncate", err)
		testutil.FailErr(t, "close", c.CloseHandle(handle))
		attr, err := c.Lstat(rp("empty.sh"))
		testutil.FailErr(t, "lstat", err)
		if attr.Mode != want {
			t.Fatalf("mode after empty open-truncate = %v, want %v", attr.Mode, want)
		}
	})
}
