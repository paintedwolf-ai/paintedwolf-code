package repochange

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/fsnotify/fsnotify"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A checkout can borrow ref storage while keeping HEAD and the registry
// for its linked worktrees in its own Git directory.
func linkedStorage(t *testing.T, f *repositoryFixture, count int) (string, []string) {
	t.Helper()
	main, others := f.repository(t, 0, count)
	dir := filepath.Join(main, ".git")
	common := makeDir(t, filepath.Join(filepath.Dir(main), "shared"))
	makeDir(t, filepath.Join(common, "objects"))
	makeDir(t, filepath.Join(common, "info"))
	testutil.FailErr(t, "move refs", os.Rename(filepath.Join(dir, "refs"), filepath.Join(common, "refs")))
	for _, name := range []string{"HEAD", "packed-refs", "config"} {
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(common, name), []byte("seed\n"), 0o600))
	}
	for _, name := range []string{"objects", "refs", "info", "packed-refs", "config"} {
		testutil.FailErr(t, "link "+name, os.Symlink(filepath.Join(common, name), filepath.Join(dir, name)))
	}
	testutil.FailErr(t, "remove logs", os.RemoveAll(filepath.Join(dir, "logs")))
	return main, others
}

func TestLinkedStorageReportsPrivateChanges(t *testing.T) {
	for _, delivery := range []string{"direct", "overflow", "reopen", "refused", "recursive", "recursive refused"} {
		t.Run(delivery, func(t *testing.T) {
			f := newRepositoryFixture(t)
			main, _ := linkedStorage(t, f, 0)
			dir := filepath.Join(main, ".git")
			f.watches.recursive = delivery == "recursive" || delivery == "recursive refused"
			refused := delivery == "refused" || delivery == "recursive refused"
			f.refuseFolders(func(folder string) bool { return refused && folder == dir })
			reader := f.checkout(main)
			repo := reader.repository
			if repo == nil || repo.surfaces.commonDir == dir {
				t.Fatal("expected a checkout with separate shared storage")
			}
			indices := 0
			t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) {
				if ev.ProjectDir == main && ev.Kind == IndexChanged {
					indices++
				}
			}))
			head, index := filepath.Join(dir, "HEAD"), filepath.Join(dir, "index")
			for i, state := range []string{"first", "second"} {
				if i == 0 && delivery == "reopen" {
					repo.failed(t.Context(), errors.New("stream lost"))
				}
				for _, file := range []string{head, index} {
					testutil.FailErr(t, "write "+file, os.WriteFile(file, []byte(state), 0o600))
				}
				switch {
				case i == 0 && delivery == "overflow":
					repo.failed(t.Context(), fsnotify.ErrEventOverflow)
				case i == 0 && delivery == "reopen", refused:
					compareUnwatched(t.Context(), []*refObserver{reader})
				default:
					if !repo.follows(dir) {
						t.Fatal("lost the checkout watch")
					}
					for _, file := range []string{head, index} {
						repo.observe(t.Context(), fsnotify.Event{Name: file, Op: fsnotify.Write})
					}
				}
				if kind := takeChange(reader); kind != HeadMoved || indices != i+1 {
					t.Fatalf("%s change reported kind %d and %d index changes", state, kind, indices)
				}
			}
		})
	}
}

func TestClosingOneCheckoutKeepsTheSharedRegistry(t *testing.T) {
	for _, first := range []int{0, 1} {
		f := newRepositoryFixture(t)
		main, others := linkedStorage(t, f, 1)
		readers := []*refObserver{f.checkout(main), f.checkout(others[0])}
		readers[first].close()
		remaining := readers[1-first]
		repo := remaining.repository
		admin := filepath.Join(main, ".git", "worktrees", "side-0")
		if !repo.follows(admin) || !repo.follows(filepath.Dir(admin)) {
			t.Fatalf("closing %s dropped the live registry", readers[first].root)
		}
		file := filepath.Join(admin, "locked")
		testutil.FailErr(t, "lock checkout", os.WriteFile(file, []byte("busy"), 0o600))
		repo.observe(t.Context(), fsnotify.Event{Name: file, Op: fsnotify.Create})
		if takeChange(remaining) != HeadMoved {
			t.Fatal("the remaining checkout missed a registry change")
		}
		remaining.close()
		if f.watches.spentForTest() != 0 || len(f.watches.byFolder) != 0 {
			t.Fatal("the watch survived both checkouts")
		}
	}
}

func TestReplacementOfPrivateGitStorage(t *testing.T) {
	f := newRepositoryFixture(t)
	main, _ := linkedStorage(t, f, 0)
	reader := f.checkout(main)
	repo, dir := reader.repository, reader.surfaces.gitDir
	aside := filepath.Join(main, "aside")
	before := f.added[dir]
	testutil.FailErr(t, "move checkout directory", os.Rename(dir, aside))
	testutil.FailErr(t, "put checkout directory back", os.Rename(aside, dir))
	head := filepath.Join(dir, "HEAD")
	testutil.FailErr(t, "switch branches", os.WriteFile(head, []byte("first"), 0o600))
	repo.observe(t.Context(), fsnotify.Event{Name: dir, Op: fsnotify.Rename})
	if takeChange(reader) != HeadMoved || f.added[dir] == before {
		t.Fatal("the checkout did not compare and register its replacement")
	}
	testutil.FailErr(t, "move checkout away", os.Rename(dir, aside))
	repo.observe(t.Context(), fsnotify.Event{Name: dir, Op: fsnotify.Remove})
	if repo.follows(dir) || takeChange(reader) != HeadMoved {
		t.Fatal("the checkout did not retire its missing directory")
	}
	testutil.FailErr(t, "return checkout", os.Rename(aside, dir))
	reader.arm(t.Context())
	if reader.repository == nil || !reader.repository.follows(dir) || takeChange(reader) != HeadMoved {
		t.Fatal("the checkout did not resume when its directory returned")
	}
	testutil.FailErr(t, "switch again", os.WriteFile(head, []byte("second"), 0o600))
	reader.repository.observe(t.Context(), fsnotify.Event{Name: head, Op: fsnotify.Write})
	if takeChange(reader) != HeadMoved {
		t.Fatal("missed a change after returning")
	}
}

func TestRepointedLogDirectoryLeavesItsFirstRegistration(t *testing.T) {
	for _, delivery := range []string{"rename", "rescan"} {
		t.Run(delivery, func(t *testing.T) {
			f := newRepositoryFixture(t)
			main, _ := linkedStorage(t, f, 0)
			entry := filepath.Join(main, ".git", "logs")
			base := filepath.Dir(main)
			if delivery == "rescan" {
				base = filepath.Dir(entry)
			}
			first, second := makeDir(t, filepath.Join(base, "first")), makeDir(t, filepath.Join(base, "second"))
			testutil.FailErr(t, "link first log directory", os.Symlink(first, entry))
			reader := f.checkout(main)
			if !reader.repository.follows(first) {
				t.Fatal("the first log directory has no watch")
			}
			testutil.FailErr(t, "unlink log directory", os.Remove(entry))
			testutil.FailErr(t, "link second log directory", os.Symlink(second, entry))
			if delivery == "rescan" {
				reader.repository.compareAll(t.Context())
			} else {
				reader.repository.observe(t.Context(), fsnotify.Event{Name: entry, Op: fsnotify.Rename})
			}
			if takeChange(reader) != HeadMoved || reader.repository.follows(first) || !reader.repository.follows(second) {
				t.Fatal("the watch did not move to the second log directory")
			}
			for _, dir := range []string{first, second} {
				file := filepath.Join(dir, "HEAD")
				testutil.FailErr(t, "write reflog", os.WriteFile(file, []byte("switched"), 0o600))
				reader.repository.observe(t.Context(), fsnotify.Event{Name: file, Op: fsnotify.Create})
				if moved := takeChange(reader) == HeadMoved; moved != (dir == second) {
					t.Fatalf("unexpected report for %s, moved=%t", dir, moved)
				}
			}
		})
	}
}
