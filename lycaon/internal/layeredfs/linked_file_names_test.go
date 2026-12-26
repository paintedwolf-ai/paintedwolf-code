package layeredfs

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// gitInPlace keeps the files below .git on the host under their own names, as a private
// repository does.
type gitInPlace struct {
	LowerProvider
	trunk string
}

func (g gitInPlace) ResolveMutableGitTarget(rel string) (string, bool, bool, error) {
	if rel == ".git" || strings.HasPrefix(rel, ".git/") || rel == "nested/.git" || strings.HasPrefix(rel, "nested/.git/") {
		return filepath.Join(g.trunk, filepath.FromSlash(rel)), rel == ".git" || rel == "nested/.git", true, nil
	}
	return "", false, false, nil
}

func (f logFixture) withGitInPlace(c *Core) *Core {
	c.cfg.GitAllowPassthrough = true
	c.roots.providers["primary"] = gitInPlace{LowerProvider: c.roots.providers["primary"], trunk: f.trunk}
	return c
}

// A file with two names stays that file when one of them goes, whatever takes the name away and
// whatever happens to the file afterwards.
func TestAFileKeepsItsBytesUnderTheNameItHasLeft(t *testing.T) {
	goes := map[string]func(*Core, string) error{
		"removed": func(c *Core, name string) error { return c.Unlink(primary(name), false) },
		"renamed": func(c *Core, name string) error { return c.Rename(primary(name), primary(name+"-moved")) },
		"replaced": func(c *Core, name string) error {
			if _, err := c.WriteFile(primary(name+"-new"), []byte("another file"), 0o644); err != nil {
				return err
			}
			return c.Rename(primary(name+"-new"), primary(name))
		},
	}
	for _, folder := range []string{"work", ".git/objects"} {
		first, second := folder+"/first", folder+"/second"
		for how, drop := range goes {
			for gone, left := range map[string]string{first: second, second: first} {
				t.Run(filepath.Base(folder)+"/"+filepath.Base(gone)+" "+how, func(t *testing.T) {
					f := newLogFixture(t, map[string]string{"work/seed": "", ".git/objects/seed": ""})
					c := f.withGitInPlace(f.open(t))
					expect := func(when, want string) {
						t.Helper()
						if raw, err := c.ReadFile(primary(left)); err != nil || string(raw) != want {
							t.Fatalf("%s: %q, %v, want %q", when, raw, err, want)
						}
					}
					_, err := c.WriteFile(primary(first), []byte("one"), 0o644)
					testutil.FailErr(t, "write", err)
					_, err = c.Link(primary(first), primary(second))
					testutil.FailErr(t, "link", err)
					held, _, err := c.Open(primary(gone), OpenReadWrite, 0o644)
					testutil.FailErr(t, "open", err)

					testutil.FailErr(t, "drop a name", drop(c, gone))
					expect("read", "one")
					_, err = c.WriteHandle(held, []byte("two"), 0)
					testutil.FailErr(t, "write through the open file", err)
					expect("read after a write through the open file", "two")
					testutil.FailErr(t, "sync", c.SyncGitOverlayTo("primary", ".", filepath.Join(f.trunk, ".git")))
					expect("read after a sync", "two")
					_, err = c.WriteHandle(held, []byte("six"), 0)
					testutil.FailErr(t, "write through the file open across the sync", err)
					testutil.FailErr(t, "close", c.CloseHandle(held))
					expect("read after closing", "six")
					_, err = c.WriteFile(primary(left), []byte("last"), 0o600)
					testutil.FailErr(t, "write under the name left", err)
					testutil.FailErr(t, "rename the name left", c.Rename(primary(left), primary(left+"-kept")))
					left += "-kept"
					expect("read under a new name", "last")

					exit(c)
					c, _ = f.resume(t)
					f.withGitInPlace(c)
					expect("read after resuming", "last")
				})
			}
		}
	}
}

// The engine may stop after a step changed the host and before the log says so. The folder is then as
// it was before the step or after it, for every step and however many names the file has.
func TestAStopBeforeTheRecordLeavesTheFolderBeforeOrAfterTheStep(t *testing.T) {
	steps := map[string]func(c *Core, folder string) error{
		"remove": func(c *Core, folder string) error { return c.Unlink(primary(folder+"/first"), false) },
		"rename": func(c *Core, folder string) error {
			return c.Rename(primary(folder+"/first"), primary(folder+"/moved"))
		},
		"replace": func(c *Core, folder string) error {
			return c.Rename(primary(folder+"/other"), primary(folder+"/first"))
		},
		"link": func(c *Core, folder string) error {
			_, err := c.Link(primary(folder+"/first"), primary(folder+"/moved"))
			return err
		},
		"create": func(c *Core, folder string) error {
			_, err := c.WriteFile(primary(folder+"/moved"), []byte("new"), 0o644)
			return err
		},
		"symlink": func(c *Core, folder string) error {
			_, err := c.Symlink("first", primary(folder+"/moved"))
			return err
		},
		"mkdir": func(c *Core, folder string) error {
			_, err := c.Mkdir(primary(folder+"/moved"), 0o755)
			return err
		},
		"truncate": func(c *Core, folder string) error {
			_, err := c.SetAttr(primary(folder+"/first"), SetAttrRequest{Size: new(int64(1))})
			return err
		},
		"rename folder": func(c *Core, folder string) error {
			return c.Rename(primary(folder), primary(filepath.Dir(folder)+"/renamed"))
		},
	}
	for _, folder := range []string{"work/files", ".git/objects/files"} {
		for name, step := range steps {
			for _, names := range []int{1, 2} {
				t.Run(fmt.Sprintf("%s/%s with %d names", filepath.Dir(folder), name, names), func(t *testing.T) {
					f := newLogFixture(t, map[string]string{folder + "/seed": "seed"})
					c := f.withGitInPlace(f.open(t))
					for file, content := range map[string]string{"first": "one", "other": "two"} {
						_, err := c.WriteFile(primary(folder+"/"+file), []byte(content), 0o644)
						testutil.FailErr(t, "write", err)
					}
					if names == 2 {
						_, err := c.Link(primary(folder+"/first"), primary(folder+"/second"))
						testutil.FailErr(t, "link", err)
					}
					before := tree(t, c)
					log := filepath.Join(f.backing, "journal", workingLogName)
					recorded, err := os.Stat(log)
					testutil.FailErr(t, "stat log", err)
					kept := keepWorkingFiles(t, f.backing)
					testutil.FailErr(t, name, step(c, folder))
					after := tree(t, c)
					exit(c)
					kept()
					testutil.FailErr(t, "drop the step's record", os.Truncate(log, recorded.Size()))

					c, _ = f.resume(t)
					f.withGitInPlace(c)
					if got := tree(t, c); !reflect.DeepEqual(got, before) && !reflect.DeepEqual(got, after) {
						t.Fatalf("resumed as %v, neither %v nor %v", got, before, after)
					}
				})
			}
		}
	}
	t.Run("rename folder with a nested repository", func(t *testing.T) {
		f := newLogFixture(t, map[string]string{"nested/src.txt": "src", "nested/.git/HEAD": "ref: refs/heads/main\n"})
		c := f.withGitInPlace(f.open(t))
		for file, content := range map[string]string{"first": "one", "other": "two"} {
			_, err := c.WriteFile(primary("nested/.git/"+file), []byte(content), 0o644)
			testutil.FailErr(t, "write", err)
		}
		before := tree(t, c)
		log := filepath.Join(f.backing, "journal", workingLogName)
		recorded, err := os.Stat(log)
		testutil.FailErr(t, "stat log", err)
		kept := keepWorkingFiles(t, f.backing)
		testutil.FailErr(t, "rename folder with a nested repository", c.Rename(primary("nested"), primary("renamed")))
		after := tree(t, c)
		exit(c)
		kept()
		testutil.FailErr(t, "drop the step's record", os.Truncate(log, recorded.Size()))

		c, _ = f.resume(t)
		f.withGitInPlace(c)
		if got := tree(t, c); !reflect.DeepEqual(got, before) && !reflect.DeepEqual(got, after) {
			t.Fatalf("resumed as %v, neither %v nor %v", got, before, after)
		}
	})
}

// keepWorkingFiles returns what puts back the working files a step removed. The view removes such a
// file only once the log has the step, so a stop before that finds it still there.
func keepWorkingFiles(t *testing.T, backing string) func() {
	t.Helper()
	working, kept := filepath.Join(backing, "working"), t.TempDir()
	entries, err := os.ReadDir(working)
	testutil.FailErr(t, "list working files", err)
	for _, entry := range entries {
		testutil.FailErr(t, "keep a working file", os.Link(filepath.Join(working, entry.Name()), filepath.Join(kept, entry.Name())))
	}
	return func() {
		for _, entry := range entries {
			if err := os.Link(filepath.Join(kept, entry.Name()), filepath.Join(working, entry.Name())); err != nil && !errors.Is(err, os.ErrExist) {
				testutil.FailErr(t, "put a working file back", err)
			}
		}
	}
}

// A stop while the record is being written leaves the log without it, so the working file the step
// did away with has to be there still. The record goes through a pipe that cannot hold all of it.
func TestAWorkingFileStaysUntilTheLogHasTheStep(t *testing.T) {
	f := newLogFixture(t, nil)
	c := f.open(t)
	t.Cleanup(func() { _ = c.ReleaseView() })
	for file, content := range map[string]string{"first": "one", "other": "two"} {
		_, err := c.WriteFile(primary(file), []byte(content), 0o644)
		testutil.FailErr(t, "write", err)
	}
	const recordAtLeast = 1 << 20
	testutil.FailErr(t, "set attribute", c.SetXattr(primary("other"), "user.large", make([]byte, recordAtLeast), true))
	working := func() (names []string) {
		t.Helper()
		entries, err := os.ReadDir(filepath.Join(f.backing, "working"))
		testutil.FailErr(t, "list working files", err)
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		return names
	}
	before := working()

	record, log, err := os.Pipe()
	testutil.FailErr(t, "pipe", err)
	defer func() { _ = record.Close() }()
	c.wal.close()
	c.wal.mu.Lock()
	c.wal.file = log
	c.wal.mu.Unlock()
	replaced := make(chan error, 1)
	go func() {
		err := c.Rename(primary("other"), primary("first"))
		if err != nil {
			_ = log.Close()
		}
		replaced <- err
	}()

	header := make([]byte, workingRecordHeader)
	_, err = io.ReadFull(record, header)
	testutil.FailErr(t, "read the record's start", err)
	size := int64(binary.BigEndian.Uint32(header))
	if size < recordAtLeast {
		t.Fatalf("a record of %d bytes fits into the pipe", size)
	}
	if got := working(); !reflect.DeepEqual(got, before) {
		t.Errorf("working files while the record is written: %v, before the step %v", got, before)
	}
	_, err = io.CopyN(io.Discard, record, size)
	testutil.FailErr(t, "read the record", err)
	testutil.FailErr(t, "replace", <-replaced)
	if got := working(); len(got) != len(before)-1 {
		t.Errorf("working files after the step: %v, before it %v", got, before)
	}
}

func TestAResumedViewKeepsAFileThatLostAName(t *testing.T) {
	for _, folder := range []string{"work", ".git/objects"} {
		t.Run(filepath.Base(folder), func(t *testing.T) {
			f := newLogFixture(t, map[string]string{"work/seed": "", ".git/objects/seed": ""})
			c := f.withGitInPlace(f.open(t))
			_, err := c.WriteFile(primary(folder+"/temporary"), []byte("one"), 0o644)
			testutil.FailErr(t, "write", err)
			_, err = c.Link(primary(folder+"/temporary"), primary(folder+"/final"))
			testutil.FailErr(t, "link", err)
			testutil.FailErr(t, "unlink", c.Unlink(primary(folder+"/temporary"), false))
			exit(c)
			c, _ = f.resume(t)
			f.withGitInPlace(c)
			if raw, err := c.ReadFile(primary(folder + "/final")); err != nil || string(raw) != "one" {
				t.Fatalf("after resuming: %q, %v", raw, err)
			}
			if _, err := c.Lstat(primary(folder + "/temporary")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the removed name is back: %v", err)
			}
		})
	}
}

// A private repository keeps its files apart from the work tree's, so a file cannot be in both.
// Programs that move files copy them across devices themselves.
func TestAFileIsNotSharedBetweenTheWorkTreeAndItsRepository(t *testing.T) {
	f := newLogFixture(t, map[string]string{"work/file": "work", ".git/file": "git", "work/folder/x": "", ".git/folder/x": ""})
	c := f.withGitInPlace(f.open(t))
	t.Cleanup(func() { _ = c.ReleaseView() })
	for from, to := range map[string]string{"work/file": ".git/new", ".git/file": "work/new"} {
		if _, err := c.Link(primary(from), primary(to)); !errors.Is(err, syscall.EXDEV) {
			t.Errorf("link %s to %s: %v", from, to, err)
		}
	}
	for from, to := range map[string]string{"work/file": ".git/new", ".git/file": "work/new", "work/folder": ".git/moved", ".git/folder": "work/moved"} {
		if err := c.Rename(primary(from), primary(to)); !errors.Is(err, syscall.EXDEV) {
			t.Errorf("rename %s to %s: %v", from, to, err)
		}
	}
	for path, want := range map[string]string{"work/file": "work", ".git/file": "git"} {
		if raw, err := c.ReadFile(primary(path)); err != nil || string(raw) != want {
			t.Errorf("%s afterwards: %q, %v", path, raw, err)
		}
	}
}
