package scratch_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestEnsureCreatesOnePrivateFolderPerSession(t *testing.T) {
	stateRoot := t.TempDir()
	folders := scratch.New(stateRoot)

	dir, err := folders.Ensure("chat-1")
	testutil.FailErr(t, "ensure chat-1", err)
	want := filepath.Join(fspath.CanonicalPath(stateRoot), "scratch", "chat-1")
	if dir.Scratch != want {
		t.Fatalf("Ensure = %+v, want %q", dir, want)
	}
	info, err := os.Stat(dir.Scratch)
	testutil.FailErr(t, "stat folder", err)
	if !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("folder mode = %v, want a 0700 directory", info.Mode())
	}

	testutil.FailErr(t, "write probe", os.WriteFile(filepath.Join(dir.Scratch, "probe.txt"), []byte("kept"), 0o600))
	again, err := folders.Ensure("chat-1")
	testutil.FailErr(t, "ensure again", err)
	if again != dir {
		t.Fatalf("second Ensure = %+v, want %+v", again, dir)
	}
	if raw, err := os.ReadFile(filepath.Join(dir.Scratch, "probe.txt")); err != nil || string(raw) != "kept" {
		t.Fatalf("Ensure disturbed existing contents: %q, %v", raw, err)
	}

	worker, err := folders.Ensure("worker-child")
	testutil.FailErr(t, "ensure worker", err)
	if filepath.Dir(worker.Scratch) != filepath.Dir(dir.Scratch) {
		t.Fatalf("worker folder %+v is not a sibling of %+v", worker, dir)
	}
}

func TestEnsureRefusesAPlantedLink(t *testing.T) {
	stateRoot := t.TempDir()
	folders := scratch.New(stateRoot)
	testutil.FailErr(t, "mkdir scratch root", os.MkdirAll(filepath.Join(stateRoot, "scratch"), 0o700))
	target := t.TempDir()
	testutil.FailErr(t, "plant link", os.Symlink(target, filepath.Join(stateRoot, "scratch", "chat-1")))

	if dir, err := folders.Ensure("chat-1"); err == nil {
		t.Fatalf("Ensure followed a planted link to %+v", dir)
	}
}

func TestEnsureRefusesALinkedScratchRoot(t *testing.T) {
	stateRoot := t.TempDir()
	folders := scratch.New(stateRoot)
	testutil.FailErr(t, "plant root link", os.Symlink(t.TempDir(), filepath.Join(stateRoot, "scratch")))

	if dir, err := folders.Ensure("chat-1"); err == nil {
		t.Fatalf("Ensure followed a linked scratch root to %+v", dir)
	}
}

func TestSessionIDsNameOneFolder(t *testing.T) {
	folders := scratch.New(t.TempDir())
	for _, id := range []string{"", ".", "..", "a/b", `a\b`, "../chat"} {
		if _, err := folders.Ensure(id); !errors.Is(err, scratch.ErrInvalidSessionID) {
			t.Fatalf("Ensure(%q) err = %v, want ErrInvalidSessionID", id, err)
		}
		if err := folders.Remove(t.Context(), id); !errors.Is(err, scratch.ErrInvalidSessionID) {
			t.Fatalf("Remove(%q) err = %v, want ErrInvalidSessionID", id, err)
		}
	}
}

func TestRemoveDeletesOnlyNamedSessions(t *testing.T) {
	folders := scratch.New(t.TempDir())
	coordinator, err := folders.Ensure("chat-1")
	testutil.FailErr(t, "ensure chat-1", err)
	worker, err := folders.Ensure("worker-1")
	testutil.FailErr(t, "ensure worker-1", err)
	other, err := folders.Ensure("chat-2")
	testutil.FailErr(t, "ensure chat-2", err)
	testutil.FailErr(t, "write other", os.WriteFile(filepath.Join(other.Scratch, "keep.txt"), []byte("x"), 0o600))

	testutil.FailErr(t, "remove tree", folders.Remove(t.Context(), "chat-1", "worker-1", "never-created"))
	for _, dir := range []string{coordinator.Scratch, coordinator.Output, worker.Scratch, worker.Output} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("%q survived Remove: %v", dir, err)
		}
	}
	if _, err := os.Stat(filepath.Join(other.Scratch, "keep.txt")); err != nil {
		t.Fatalf("unrelated session scratch was removed: %v", err)
	}
}

func TestReclaimKeepsSessionsInUse(t *testing.T) {
	folders := scratch.New(t.TempDir())
	idle, err := folders.Ensure("idle")
	testutil.FailErr(t, "ensure idle", err)
	busy, err := folders.Ensure("busy")
	testutil.FailErr(t, "ensure busy", err)
	testutil.FailErr(t, "write busy", os.WriteFile(filepath.Join(busy.Scratch, "live.txt"), []byte("x"), 0o600))

	folders.BindNames(sessionNames{sessions: map[string]string{"busy": "id", "idle": "idle-id"}})
	var released []string
	kept, err := folders.Reclaim(t.Context(), func(id string) (func(), bool) {
		if id == "id" {
			return nil, false
		}
		return func() { released = append(released, id) }, true
	})
	testutil.FailErr(t, "reclaim", err)
	if !slices.Equal(kept, []string{"busy"}) {
		t.Fatalf("kept = %v, want [busy]", kept)
	}
	if !slices.Equal(released, []string{"idle-id"}) {
		t.Fatalf("released = %v, want [idle-id]", released)
	}
	if _, err := os.Stat(idle.Scratch); !os.IsNotExist(err) {
		t.Fatalf("idle scratch survived Reclaim: %v", err)
	}
	if _, err := os.Stat(filepath.Join(busy.Scratch, "live.txt")); err != nil {
		t.Fatalf("busy scratch was removed: %v", err)
	}
}

func TestInventoryCountsFilesNotFolders(t *testing.T) {
	folders := scratch.New(t.TempDir())
	present, bytes, err := folders.Inventory(t.Context())
	testutil.FailErr(t, "inventory before any folder", err)
	if present || bytes != 0 {
		t.Fatalf("missing root: present=%v bytes=%d", present, bytes)
	}

	dir, err := folders.Ensure("chat-1")
	testutil.FailErr(t, "ensure", err)
	present, _, err = folders.Inventory(t.Context())
	testutil.FailErr(t, "inventory of empty folder", err)
	if present {
		t.Fatal("an empty folder reported content")
	}

	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(dir.Scratch, "out.txt"), []byte("hello"), 0o600))
	present, bytes, err = folders.Inventory(t.Context())
	testutil.FailErr(t, "inventory", err)
	if !present || bytes != 5 {
		t.Fatalf("inventory = present %v, %d bytes; want present, 5 bytes", present, bytes)
	}
}

func TestReclaimKeepsTheExactFolderHeld(t *testing.T) {
	f := scratch.New(t.TempDir())
	const name = "abcdefghij"
	f.BindNames(sessionNames{sessions: map[string]string{name: "id"}})
	dirs, err := f.Ensure(name)
	testutil.FailErr(t, "create live folders", err)
	testutil.FailErr(t, "create live database", f.CreateDatabase(name))
	paths := []string{dirs.Scratch, dirs.Output, dirs.Database}
	for _, dir := range paths {
		testutil.FailErr(t, "write live file", os.WriteFile(filepath.Join(dir, "live"), []byte(name), 0o600))
	}
	neighbor, err := f.Ensure(" " + name)
	testutil.FailErr(t, "prepare neighbor", err)
	testutil.FailErr(t, "prepare neighbor database", f.CreateDatabase(" "+name))
	for _, dir := range []string{neighbor.Scratch, neighbor.Output, neighbor.Database} {
		if filepath.Base(dir) != " "+name {
			t.Fatalf("wrong neighbor: %s", dir)
		}
		testutil.FailErr(t, "write neighbor", os.WriteFile(filepath.Join(dir, "live"), []byte("neighbor"), 0o600))
	}
	hold := func(id string) (func(), bool) {
		if id == "id" {
			return nil, false
		}
		return func() {}, true
	}
	_, err = f.Reclaim(t.Context(), hold)
	testutil.FailErr(t, "reclaim neighbor", err)
	for _, dir := range paths {
		if _, err := os.Stat(filepath.Join(filepath.Dir(dir), " "+name)); !os.IsNotExist(err) {
			t.Errorf("unclaimed neighbor still present beside %s: %v", dir, err)
		}
		if b, err := os.ReadFile(filepath.Join(dir, "live")); err != nil || string(b) != name {
			t.Errorf("lost held file under %s: %q %v", dir, b, err)
		}
	}
}

func TestReclaimBindsTheListingBeforeTheClaim(t *testing.T) {
	f := scratch.New(t.TempDir())
	const name = "abcdefghij"
	f.BindNames(sessionNames{sessions: map[string]string{name: "session"}})
	dirs, err := f.Ensure(name)
	testutil.FailErr(t, "create work areas", err)
	released := false
	_, err = f.Reclaim(t.Context(), func(string) (func(), bool) {
		testutil.FailErr(t, "move listed output", os.Rename(dirs.Output, dirs.Output+"-saved"))
		testutil.FailErr(t, "replace output", os.Mkdir(dirs.Output, 0700))
		return func() { released = true }, true
	})
	if err == nil || !released {
		t.Fatalf("changed area: released=%v err=%v", released, err)
	}
	for _, path := range []string{dirs.Output, dirs.Output + "-saved"} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("lost %s: %v", path, err)
		}
	}
}

func TestReclaimKeepsWorkWhenAssignmentsAreUnreadable(t *testing.T) {
	f := scratch.New(t.TempDir())
	dirs, err := f.Ensure("unassigned")
	testutil.FailErr(t, "create candidate", err)
	lookup := errors.New("session list unavailable")
	f.BindNames(sessionNames{err: lookup})
	_, err = f.Reclaim(t.Context(), func(string) (func(), bool) { return func() {}, true })
	if !errors.Is(err, lookup) {
		t.Fatalf("assignment failure: %v", err)
	}
	if _, err := os.Stat(dirs.Scratch); err != nil {
		t.Fatalf("lost unverified folder: %v", err)
	}
}

type chatNames struct {
	sessionNames
	list func(root string) ([]scratch.WorkArea, error)
}

func (n chatNames) WorkAreas(_ context.Context, root string) ([]scratch.WorkArea, error) {
	return n.list(root)
}

func TestReclaimChecksTheWholeChatBeforeClearing(t *testing.T) {
	for _, state := range []string{"joined", "unreadable", "missing mode", "late open"} {
		t.Run(state, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := scratch.New(t.TempDir())
				worker, err := f.Ensure("worker")
				testutil.FailErr(t, "create worker scratch", err)
				testutil.FailErr(t, "create shared database", f.CreateDatabase("chat"))
				dir, err := f.DatabasePath("chat")
				testutil.FailErr(t, "find shared database", err)
				mode := string(api.SessionModeAgent)
				rows := []scratch.WorkArea{
					{ID: "root", ScratchName: "chat", RootSessionID: "root", EffectiveMode: mode},
					{ID: "child", ScratchName: "worker", RootSessionID: "root", EffectiveMode: mode},
				}
				if state == "missing mode" {
					rows[1].EffectiveMode = ""
				}
				held := map[string]bool{}
				opened := make(chan error, 1)
				first := true
				unreadable := errors.New("membership unavailable")
				f.BindNames(chatNames{list: func(root string) ([]scratch.WorkArea, error) {
					if root == "" {
						return rows, nil
					}
					if root != "root" || !held[root] {
						t.Fatalf("listing %q while holding %v", root, held)
					}
					if first {
						first = false
						return rows, nil
					}
					if !held["child"] {
						t.Fatal("final read without the worker")
					}
					switch state {
					case "joined":
						return append(rows, scratch.WorkArea{ID: "new", ScratchName: "late", RootSessionID: root, EffectiveMode: mode}), nil
					case "unreadable":
						return nil, unreadable
					case "late open":
						go func() {
							release, err := f.HoldDatabase(t.Context(), "chat")
							if err == nil {
								defer release()
								_, err = os.Stat(dir)
							}
							opened <- err
						}()
						synctest.Wait()
						if len(opened) != 0 {
							t.Fatal("new worker opened during cleanup")
						}
					}
					return rows, nil
				}})
				kept, err := f.Reclaim(t.Context(), func(id string) (func(), bool) {
					held[id] = true
					return func() { delete(held, id) }, true
				})
				if len(held) != 0 {
					t.Fatalf("claims not released: %v", held)
				}
				if state == "late open" {
					testutil.FailErr(t, "clear idle chat", err)
					if err := <-opened; !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("database visible after clear: %v", err)
					}
					return
				}
				want := map[string]error{"unreadable": unreadable, "missing mode": scratch.ErrNameUnavailable}
				if !errors.Is(err, want[state]) || !slices.Equal(kept, []string{"chat", "worker"}) {
					t.Fatalf("kept %v, error %v", kept, err)
				}
				for _, path := range []string{dir, worker.Scratch, worker.Output} {
					if _, err := os.Stat(path); err != nil {
						t.Errorf("lost %s: %v", path, err)
					}
				}
			})
		})
	}
}
