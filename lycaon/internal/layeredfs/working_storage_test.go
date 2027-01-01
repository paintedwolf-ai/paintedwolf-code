//go:build darwin || linux

package layeredfs

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Storage is lost only when its place is there and it is not. A view whose storage is out of reach keeps
// what it holds until the storage is back.
func TestOnlyStorageGoneFromItsPlaceIsLost(t *testing.T) {
	t.Parallel()
	qp := QualifiedPath{RootID: "primary", Rel: "a.txt"}
	edited := func(t *testing.T) (*Core, string) {
		core, _, backing := newSingleRootTestCore(t)
		_, err := core.WriteFile(qp, []byte("one\n"), 0o644)
		testutil.FailErr(t, "write", err)
		if !core.ParkBacking() {
			t.Fatal("an idle view did not park")
		}
		return core, backing
	}

	t.Run("lost", func(t *testing.T) {
		t.Parallel()
		core, backing := edited(t)
		testutil.FailErr(t, "lose the storage", os.RemoveAll(backing))
		if _, err := core.ReadFile(qp); !errors.Is(err, ErrWorkingStorageLost) {
			t.Fatalf("read without storage = %v", err)
		}
		testutil.FailErr(t, "release", core.ReleaseView())
	})
	t.Run("out of reach", func(t *testing.T) {
		t.Parallel()
		core, backing := edited(t)
		volume := filepath.Dir(backing)
		testutil.FailErr(t, "take the volume away", os.Rename(volume, volume+".away"))
		if err := core.ReleaseView(); !errors.Is(err, ErrBackingUnavailable) {
			t.Fatalf("release without the volume = %v", err)
		}
		testutil.FailErr(t, "use its place", os.Mkdir(volume, 0o700))
		if err := core.ReleaseView(); !errors.Is(err, ErrBackingUnavailable) {
			t.Fatalf("release with another folder in its place = %v", err)
		}
		testutil.FailErr(t, "clear its place", os.Remove(volume))
		testutil.FailErr(t, "bring the volume back", os.Rename(volume+".away", volume))
		testutil.FailErr(t, "release", core.ReleaseView())
		kept, err := ReadWorkingChanges(backing)
		if err != nil || len(kept.Changes) != 1 || kept.Changes[0].Path != qp {
			t.Fatalf("kept %+v, %v", kept, err)
		}
	})
}

// A view writes its records again when only their folder is gone, and keeps recording after that.
func TestRecordsThatAreGoneAreWrittenAgain(t *testing.T) {
	t.Parallel()
	core, _, backing := newSingleRootTestCore(t)
	write := func(rel string) {
		_, err := core.WriteFile(QualifiedPath{RootID: "primary", Rel: rel}, []byte(rel), 0o644)
		testutil.FailErr(t, "write "+rel, err)
	}
	write("before.txt")
	testutil.FailErr(t, "lose the records", os.RemoveAll(filepath.Join(backing, "journal")))
	token, err := core.BeginCheckpointBarrier(t.Context())
	testutil.FailErr(t, "hold the view", err)
	testutil.FailErr(t, "let the view go", core.EndCheckpointBarrier(token))
	write("after.txt")

	kept, err := ReadWorkingChanges(backing)
	testutil.FailErr(t, "read the storage", err)
	var names []string
	for _, change := range kept.Changes {
		names = append(names, change.Path.Rel)
	}
	if len(names) != 2 || names[0] != "after.txt" || names[1] != "before.txt" {
		t.Fatalf("recorded changes %q", names)
	}
}

// A private repository lies beside the working storage. While both are out of reach its files are not
// gone: reading one says so, and nothing that would move or remove one is recorded as done.
func TestAPrivateRepositoryOutOfReachKeepsItsFiles(t *testing.T) {
	t.Parallel()
	file := QualifiedPath{RootID: "primary", Rel: ".git/refs/heads/work"}
	folder := QualifiedPath{RootID: "primary", Rel: ".git/refs"}
	for name, use := range map[string]func(*Core) error{
		"read":          func(c *Core) error { _, err := c.ReadFile(file); return err },
		"remove":        func(c *Core) error { return c.Unlink(file, false) },
		"rename folder": func(c *Core) error { return c.Rename(folder, QualifiedPath{RootID: "primary", Rel: ".git/moved"}) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			core, trunk, backing := newSingleRootTestCore(t)
			testutil.FailErr(t, "make the repository", os.MkdirAll(filepath.Join(trunk, ".git", "refs", "heads"), 0o755))
			core = logFixture{trunk: trunk}.withGitInPlace(core)
			_, err := core.WriteFile(file, []byte("commit"), 0o644)
			testutil.FailErr(t, "write a ref", err)
			volume := filepath.Dir(backing)
			testutil.FailErr(t, "take the volume away", os.Rename(volume, volume+".away"))
			err = use(core)
			testutil.FailErr(t, "bring the volume back", os.Rename(volume+".away", volume))
			if !errors.Is(err, ErrBackingUnavailable) {
				t.Errorf("without the volume: %v", err)
			}
			if raw, err := core.ReadFile(file); err != nil || string(raw) != "commit" {
				t.Errorf("with the volume back: %q, %v", raw, err)
			}
		})
	}
}

// A file the view holds is never reported as absent because its storage is. Programs in the view and the
// host's own readers take "no such file" as a fact about the file.
func TestStorageThatIsGoneIsNoMissingFile(t *testing.T) {
	t.Parallel()
	qp := QualifiedPath{RootID: "primary", Rel: "a.txt"}
	size := int64(1)
	uses := map[string]func(*Core, EntryAttr) error{
		"read":          func(c *Core, _ EntryAttr) error { _, err := c.ReadFile(qp); return err },
		"open to read":  func(c *Core, _ EntryAttr) error { _, _, err := c.Open(qp, OpenReadOnly, 0); return err },
		"open to write": func(c *Core, _ EntryAttr) error { _, _, err := c.Open(qp, OpenReadWrite, 0); return err },
		"cut short":     func(c *Core, _ EntryAttr) error { _, err := c.SetAttr(qp, SetAttrRequest{Size: &size}); return err },
		"cut short by its node": func(c *Core, a EntryAttr) error {
			_, err := c.SetAttrNode(a.NodeID, a.Generation, SetAttrRequest{Size: &size})
			return err
		},
		"read by its node": func(c *Core, a EntryAttr) error { _, err := c.OpenBackingReader(a.NodeID, a.Generation); return err },
		"read what it was": func(c *Core, _ EntryAttr) error { _, _, err := c.ReadBase(qp, 1<<10); return err },
		"create another": func(c *Core, _ EntryAttr) error {
			_, _, err := c.Open(QualifiedPath{RootID: "primary", Rel: "new.txt"}, OpenReadWrite|OpenCreate|OpenExclusive, 0o644)
			return err
		},
		"copy another up": func(c *Core, _ EntryAttr) error {
			_, _, err := c.Open(QualifiedPath{RootID: "primary", Rel: "b.txt"}, OpenReadWrite, 0)
			return err
		},
		"flush": func(c *Core, _ EntryAttr) error { return c.FlushChangedFiles(t.Context()) },
	}
	for name, use := range uses {
		for _, parked := range []bool{false, true} {
			core, trunk, backing := newSingleRootTestCore(t)
			for _, file := range []string{"a.txt", "b.txt"} {
				testutil.FailErr(t, "seed "+file, os.WriteFile(filepath.Join(trunk, file), []byte("trunk\n"), 0o644))
			}
			attr, err := core.WriteFile(qp, []byte("one\n"), 0o644)
			testutil.FailErr(t, "write", err)
			if parked && !core.ParkBacking() {
				t.Fatal("an idle view did not park")
			}
			testutil.FailErr(t, "lose the storage", os.RemoveAll(backing))
			err = use(core, attr)
			if !errors.Is(err, ErrWorkingStorageLost) || MapErrno(err) == syscall.ENOENT {
				t.Errorf("%s, parked %v: %v (%v)", name, parked, err, MapErrno(err))
			}
		}
	}
	core, _, backing := newSingleRootTestCore(t)
	_, err := core.WriteFile(qp, []byte("one\n"), 0o644)
	testutil.FailErr(t, "write", err)
	if !core.ParkBacking() {
		t.Fatal("an idle view did not park")
	}
	testutil.FailErr(t, "take the volume away", os.RemoveAll(filepath.Dir(backing)))
	if _, err := core.ReadFile(qp); !errors.Is(err, ErrBackingUnavailable) || MapErrno(err) == syscall.ENOENT {
		t.Errorf("read without the volume: %v (%v)", err, MapErrno(err))
	}
}
