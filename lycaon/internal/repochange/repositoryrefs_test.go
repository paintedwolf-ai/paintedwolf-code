package repochange

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/fsnotify/fsnotify"
	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workscope"
)

func (r *repositoryWatches) spentForTest() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	total := 0
	for _, repository := range r.byFolder {
		repository.mu.Lock()
		for _, cost := range repository.folders {
			total += cost
		}
		repository.mu.Unlock()
	}
	return total
}

// repositoryFixture watches repositories one folder at a time, on every
// platform, and counts the files read.
type repositoryFixture struct {
	t       *testing.T
	watches *repositoryWatches
	work    workscope.Group

	mu     sync.Mutex
	reads  int
	refuse func(folder string) bool
	// unreadable names the files and folders that exist and cannot be read.
	unreadable func(path string) bool
	// listing runs before a folder is listed.
	listing func(folder string)
	looks   int
	added   map[string]int
	stream  *folderStream
}

// folderStream refuses the folders its fixture names.
type folderStream struct {
	*errorTestWatcher
	fixture *repositoryFixture
}

func (s *folderStream) Add(folder string) error {
	s.fixture.mu.Lock()
	defer s.fixture.mu.Unlock()
	s.fixture.added[folder]++
	if s.fixture.refuse != nil && s.fixture.refuse(folder) {
		return errors.New("registration refused")
	}
	_, err := os.Lstat(folder)
	return err
}

func newRepositoryFixture(t *testing.T) *repositoryFixture {
	t.Helper()
	f := &repositoryFixture{t: t, added: map[string]int{}}
	f.watches = newRepositoryWatches(descriptors.MaxWatchDirectories, nil, &f.work)
	f.watches.recursive = false
	f.watches.open = func(string) (PlatformWatcher, error) {
		stream := &folderStream{errorTestWatcher: newScriptedWatcher(), fixture: f}
		f.mu.Lock()
		f.stream = stream
		f.mu.Unlock()
		return stream, nil
	}
	f.watches.readFile = func(path string) ([]byte, error) {
		f.mu.Lock()
		f.reads++
		f.mu.Unlock()
		if f.fails(path) {
			return nil, &os.PathError{Op: "open", Path: path, Err: syscall.EMFILE}
		}
		return os.ReadFile(path)
	}
	f.watches.discover = func(root string) (gitrepo.Repo, error) {
		f.mu.Lock()
		f.looks++
		f.mu.Unlock()
		repo, err := gitrepo.Discover(root)
		for _, path := range []string{gitrepo.WorktreeEntry(root), filepath.Join(repo.GitDir, "commondir")} {
			if err == nil && f.fails(path) {
				return gitrepo.Repo{Root: repo.Root}, &os.PathError{Op: "open", Path: path, Err: syscall.EMFILE}
			}
		}
		return repo, err
	}
	f.watches.readDir = func(path string) ([]os.DirEntry, error) {
		if f.listing != nil {
			f.listing(path)
		}
		if f.fails(path) {
			return nil, &os.PathError{Op: "open", Path: path, Err: syscall.EMFILE}
		}
		return os.ReadDir(path)
	}
	return f
}

// refuseFolders replaces the folders no registration succeeds for.
func (f *repositoryFixture) refuseFolders(refuse func(string) bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refuse = refuse
}

// failReads replaces the paths no read succeeds for.
func (f *repositoryFixture) failReads(unreadable func(string) bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unreadable = unreadable
}

func (f *repositoryFixture) fails(path string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.unreadable != nil && f.unreadable(path)
}

func (f *repositoryFixture) takeReads() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	reads := f.reads
	f.reads = 0
	return reads
}

func (f *repositoryFixture) checkout(root string) *refObserver {
	f.t.Helper()
	refs := &refObserver{root: root, repositories: f.watches, work: &f.work}
	f.t.Cleanup(refs.close)
	refs.arm(f.t.Context())
	return refs
}

// repository writes a main checkout with remote branches in as many folders,
// and linked checkouts beside it.
func (f *repositoryFixture) repository(t *testing.T, branches, linked int) (main string, checkouts []string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve folder", err)
	main = filepath.Join(base, "main")
	gitDir := filepath.Join(main, ".git")
	files := map[string]string{
		filepath.Join(gitDir, "HEAD"):                          "ref: refs/heads/main\n",
		filepath.Join(gitDir, "index"):                         "index",
		filepath.Join(gitDir, "logs", "HEAD"):                  "commit: seed\n",
		filepath.Join(gitDir, "logs", "refs", "heads", "main"): "commit: seed\n",
		filepath.Join(gitDir, "refs", "heads", "main"):         strings.Repeat("a", 40) + "\n",
	}
	for i := range branches {
		files[filepath.Join(gitDir, "refs", "remotes", "origin", fmt.Sprintf("team-%d", i), "topic")] = strings.Repeat("b", 40) + "\n"
	}
	for i := range linked {
		name := fmt.Sprintf("side-%d", i)
		checkout, admin := filepath.Join(base, name), filepath.Join(gitDir, "worktrees", name)
		files[filepath.Join(checkout, ".git")] = "gitdir: " + admin + "\n"
		files[filepath.Join(admin, "gitdir")] = filepath.Join(checkout, ".git") + "\n"
		files[filepath.Join(admin, "commondir")] = "../..\n"
		files[filepath.Join(admin, "HEAD")] = "ref: refs/heads/main\n"
		files[filepath.Join(admin, "index")] = "index"
		files[filepath.Join(admin, "logs", "HEAD")] = "checkout: moving\n"
		checkouts = append(checkouts, checkout)
	}
	for path, content := range files {
		makeDir(t, filepath.Dir(path))
		testutil.FailErr(t, "write "+path, os.WriteFile(path, []byte(content), 0o600))
	}
	return main, checkouts
}

// What a folder of refs or a linked checkout costs when it comes or goes
// follows its own size, not the size of the repository.
func TestAFolderThatComesOrGoesIsComparedAlone(t *testing.T) {
	work := func(branches int) map[string]int {
		f := newRepositoryFixture(t)
		main, _ := f.repository(t, branches, 1)
		refs := f.checkout(main)
		f.takeReads()
		reads := map[string]int{}
		gitDir := filepath.Join(main, ".git")
		for _, change := range []struct {
			folder, file string
			want         Kind
		}{
			{filepath.Join(gitDir, "refs", "remotes", "origin", "new"), "topic", RefsChanged},
			{filepath.Join(gitDir, "refs", "heads", "new"), "topic", HeadMoved},
			{filepath.Join(gitDir, "worktrees", "new"), "HEAD", HeadMoved},
		} {
			makeDir(t, change.folder)
			testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(change.folder, change.file), []byte("new\n"), 0o600))
			refs.repository.observe(t.Context(), fsnotify.Event{Name: change.folder, Op: fsnotify.Create})
			if got := takeChange(refs); got != change.want {
				t.Fatalf("new folder %s was reported as %d, want %d", change.folder, got, change.want)
			}
			reads["new "+change.folder[len(gitDir):]] = f.takeReads()
			testutil.FailErr(t, "remove folder", os.RemoveAll(change.folder))
			refs.repository.observe(t.Context(), fsnotify.Event{Name: change.folder, Op: fsnotify.Remove})
			if got := takeChange(refs); got != change.want {
				t.Fatalf("removed folder %s was reported as %d, want %d", change.folder, got, change.want)
			}
			reads["removed "+change.folder[len(gitDir):]] = f.takeReads()
		}
		return reads
	}
	few, many := work(1), work(60)
	for change, reads := range few {
		if reads == 0 || many[change] != reads {
			t.Errorf("%s: %d reads beside one ref, %d beside sixty", change, reads, many[change])
		}
	}
}

// The refs of a repository are registered and read once, however many of its
// checkouts are open, and every open checkout is told about them.
func TestCheckoutsShareTheWatchOfTheirRepository(t *testing.T) {
	const branches, budget = 40, 200
	f := newRepositoryFixture(t)
	f.watches.budget = descriptors.NewWatchRegistrations(budget)
	main, linked := f.repository(t, branches, 3)
	first := f.checkout(main)
	alone := f.watches.spentForTest()
	if f.takeReads() < branches {
		t.Fatal("the first checkout did not read the refs")
	}
	open := make([]*refObserver, 0, len(linked))
	for _, root := range linked {
		open = append(open, f.checkout(root))
	}
	if reads := f.takeReads(); reads >= branches {
		t.Errorf("three more checkouts read %d files; the %d refs were known", reads, branches)
	}
	// Each linked checkout adds the folder of its own log.
	if spent := f.watches.spentForTest(); spent != alone+len(linked) {
		t.Errorf("four checkouts hold %d registrations, one holds %d", spent, alone)
	}
	first.close()
	branch := filepath.Join(main, ".git", "refs", "heads", "main")
	testutil.FailErr(t, "move branch", os.WriteFile(branch, []byte("moved\n"), 0o600))
	open[0].repository.observe(t.Context(), fsnotify.Event{Name: branch, Op: fsnotify.Write})
	for i, refs := range open {
		if takeChange(refs) != HeadMoved {
			t.Errorf("checkout %d was not told about the moved branch", i)
		}
		refs.close()
	}
	if len(f.watches.byFolder) != 0 {
		t.Error("the watch outlived its last checkout")
	}
	assertAvailableWatchBudget(t, f.watches.budget, budget)
}

// A folder without a watch makes the answer incomplete, and the next read of
// Git state reports what changed there.
func TestAFolderWithoutAWatchIsComparedAtTheNextRead(t *testing.T) {
	const branches = 40
	f := newRepositoryFixture(t)
	main, _ := f.repository(t, branches, 0)
	folder := filepath.Join(main, ".git", "refs", "remotes", "origin", "team-7")
	f.refuseFolders(func(path string) bool { return path == folder })
	refs := f.checkout(main)
	if refs.complete() {
		t.Fatal("a refused folder left the coverage complete")
	}
	f.takeReads()
	for _, content := range []string{"one\n", "two\n"} {
		testutil.FailErr(t, "move ref", os.WriteFile(filepath.Join(folder, "topic"), []byte(content), 0o600))
		refs.repository.compareUnwatched(t.Context())
		if got := takeChange(refs); got != RefsChanged {
			t.Fatalf("a change in the refused folder was reported as %d", got)
		}
	}
	if reads := f.takeReads(); reads != 2 {
		t.Errorf("two comparisons of one refused file read %d files", reads)
	}
	f.refuseFolders(nil)
	refs.repository.compareUnwatched(t.Context())
	if !refs.complete() || takeChange(refs) != 0 {
		t.Fatal("a folder that could be registered again did not complete the coverage")
	}
	f.takeReads()
	refs.repository.compareUnwatched(t.Context())
	if reads := f.takeReads(); reads != 0 {
		t.Errorf("a complete watch read %d files", reads)
	}
}

// A repository with more folders than the process may watch is incomplete.
func TestARepositoryBeyondTheWatchBudgetIsIncomplete(t *testing.T) {
	f := newRepositoryFixture(t)
	f.watches.budget = descriptors.NewWatchRegistrations(12)
	main, _ := f.repository(t, 40, 0)
	if refs := f.checkout(main); refs.complete() {
		t.Fatal("a repository that did not fit the budget was reported as watched")
	}
	if spent := f.watches.spentForTest(); spent > 12 {
		t.Fatalf("spent %d of 12 registrations", spent)
	}
}

// A failed stream is opened again at the next read, which reports what changed
// in between.
func TestAFailedRepositoryStreamIsReplacedAtTheNextRead(t *testing.T) {
	f := newRepositoryFixture(t)
	main, _ := f.repository(t, 1, 0)
	refs := f.checkout(main)
	failed := f.stream
	failed.errors <- errors.New("stream failed")
	failed.events <- fsnotify.Event{}
	if refs.complete() {
		t.Fatal("a failed stream left the coverage complete")
	}
	index := filepath.Join(main, ".git", "index")
	branch := filepath.Join(main, ".git", "refs", "heads", "main")
	testutil.FailErr(t, "write index", os.WriteFile(index, []byte("staged"), 0o600))
	testutil.FailErr(t, "move branch", os.WriteFile(branch, []byte("moved\n"), 0o600))
	refs.repository.compareUnwatched(t.Context())
	if takeChange(refs) != HeadMoved || !refs.complete() || f.stream == failed {
		t.Fatal("the next read did not replace the stream and report the moved branch")
	}
}

// A Git folder that is replaced is followed again, whichever notice comes first.
func TestAReplacedGitFolderIsFollowedAgain(t *testing.T) {
	f := newRepositoryFixture(t)
	main, _ := f.repository(t, 1, 0)
	refs := f.checkout(main)
	gitDir := filepath.Join(main, ".git")
	head := filepath.Join(gitDir, "HEAD")
	aside := filepath.Join(filepath.Dir(main), "aside")
	for _, back := range []bool{false, true} {
		replaced := f.stream
		testutil.FailErr(t, "move Git folder", os.Rename(gitDir, aside))
		if !back {
			refs.repository.observe(t.Context(), fsnotify.Event{Name: gitDir, Op: fsnotify.Remove})
		}
		testutil.FailErr(t, "restore Git folder", os.Rename(aside, gitDir))
		refs.arm(t.Context())
		if back {
			refs.repository.observe(t.Context(), fsnotify.Event{Name: gitDir, Op: fsnotify.Remove})
		}
		takeChange(refs)
		if f.stream == replaced || !refs.complete() {
			t.Fatalf("restored before the notice %t: the new folder is not watched", back)
		}
		testutil.FailErr(t, "switch branch", os.WriteFile(head, fmt.Appendf(nil, "ref: refs/heads/%t\n", back), 0o600))
		refs.repository.observe(t.Context(), fsnotify.Event{Name: head, Op: fsnotify.Write})
		if takeChange(refs) != HeadMoved {
			t.Fatalf("restored before the notice %t: a switched branch was not reported", back)
		}
	}
}

// A Git folder with the same refs may take the place of another. Every open
// checkout then has another index, which only the notice about the folder tells.
func TestAnotherGitFolderWithTheSameRefsReportsEveryIndex(t *testing.T) {
	for _, recursive := range []bool{false, true} {
		f := newRepositoryFixture(t)
		f.watches.recursive = recursive
		main, linked := f.repository(t, 1, 1)
		checkouts := []*refObserver{f.checkout(main), f.checkout(linked[0])}
		reported := map[string]int{}
		unbind := RegisterObserver(func(_ context.Context, ev Event) {
			if ev.Kind == IndexChanged {
				reported[ev.ProjectDir]++
			}
		})
		gitDir, aside := filepath.Join(main, ".git"), filepath.Join(filepath.Dir(main), "aside")
		testutil.FailErr(t, "move Git folder", os.Rename(gitDir, aside))
		testutil.FailErr(t, "copy Git folder", os.CopyFS(gitDir, os.DirFS(aside)))
		for _, refs := range checkouts {
			testutil.FailErr(t, "write index", os.WriteFile(refs.surfaces.index(), []byte("another"), 0o600))
		}
		checkouts[0].repository.observe(t.Context(), fsnotify.Event{Name: gitDir, Op: fsnotify.Remove})
		unbind()
		if want := map[string]int{main: 1, linked[0]: 1}; !maps.Equal(reported, want) {
			t.Errorf("recursive %t: reported indexes %v, want %v", recursive, reported, want)
		}
		for _, refs := range checkouts {
			if takeChange(refs) != 0 {
				t.Errorf("recursive %t: the same refs were reported as changed in %s", recursive, refs.root)
			}
		}
	}
}

// Renewing the watch of a folder loses the pending notice that the folder was
// replaced. Only a comparison of the whole folder makes up for that.
func TestANoticeAboutLogsKeepsTheWatchOfTheGitFolder(t *testing.T) {
	f := newRepositoryFixture(t)
	main, linked := f.repository(t, 1, 1)
	for _, root := range []string{main, linked[0]} {
		refs := f.checkout(root)
		gitDir, logs := refs.surfaces.gitDir, refs.surfaces.logs()
		before := f.added[gitDir]
		testutil.FailErr(t, "remove logs", os.RemoveAll(logs))
		refs.repository.observe(t.Context(), fsnotify.Event{Name: logs, Op: fsnotify.Remove})
		if got := takeChange(refs); got != HeadMoved {
			t.Fatalf("removed logs were reported as %d", got)
		}
		if f.added[gitDir] != before {
			t.Errorf("a notice about logs renewed the watch of %s", gitDir)
		}
	}
}

// A read that fails says nothing about a file, new or known. The answer is
// incomplete, nothing is reported, and the next comparison finds the change.
func TestAFailedReadIsNoAnswer(t *testing.T) {
	for _, change := range []struct {
		name, notice, file, unreadable string
		want                           Kind
	}{
		{"new tag", "refs/tags/v1", "refs/tags/v1", "refs/tags/v1", RefsChanged},
		{"moved branch", "refs/heads/main", "refs/heads/main", "refs/heads/main", HeadMoved},
		{"packed refs", "packed-refs", "packed-refs", "packed-refs", HeadMoved},
		{"index", "index", "index", "index", IndexChanged},
		{"log", "logs/HEAD", "logs/HEAD", "logs/HEAD", HeadMoved},
		{"index of a linked checkout", "worktrees/side-0/index", "worktrees/side-0/index", "worktrees/side-0/index", IndexChanged},
		{"file in a new folder", "refs/remotes/origin/new", "refs/remotes/origin/new/topic", "refs/remotes/origin/new/topic", RefsChanged},
		{"new folder of refs", "refs/remotes/origin/new", "refs/remotes/origin/new/topic", "refs/remotes/origin/new", RefsChanged},
		{"folder of linked checkouts", "worktrees", "worktrees/new/HEAD", "worktrees", HeadMoved},
		{"folder of logs", "logs", "logs/refs/heads/new", "logs", HeadMoved},
	} {
		t.Run(change.name, func(t *testing.T) {
			f := newRepositoryFixture(t)
			main, linked := f.repository(t, 1, 1)
			checkouts := []*refObserver{f.checkout(main), f.checkout(linked[0])}
			indexes := 0
			t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) {
				if ev.Kind == IndexChanged {
					indexes++
				}
			}))
			reported := func() Kind {
				var kind Kind
				for _, refs := range checkouts {
					kind = max(kind, takeChange(refs))
				}
				if indexes > 0 {
					indexes, kind = 0, IndexChanged
				}
				return kind
			}
			in := func(name string) string { return filepath.Join(main, ".git", filepath.FromSlash(name)) }
			repository := checkouts[0].repository
			makeDir(t, filepath.Dir(in(change.file)))
			testutil.FailErr(t, "write file", os.WriteFile(in(change.file), []byte("changed\n"), 0o600))
			f.failReads(func(path string) bool { return path == in(change.unreadable) })
			repository.observe(t.Context(), fsnotify.Event{Name: in(change.notice), Op: fsnotify.Create})
			for _, read := range []string{"event", "read of Git state"} {
				if kind := reported(); kind != 0 || checkouts[0].complete() {
					t.Fatalf("after the %s: reported %d, complete %t; want an incomplete answer", read, kind, checkouts[0].complete())
				}
				repository.compareUnwatched(t.Context())
			}
			f.failReads(nil)
			repository.compareUnwatched(t.Context())
			if kind := reported(); kind != change.want || !checkouts[0].complete() {
				t.Errorf("once it can be read: reported %d, complete %t; want %d", kind, checkouts[0].complete(), change.want)
			}
			repository.compareUnwatched(t.Context())
			if kind := reported(); kind != 0 {
				t.Errorf("the change was reported again as %d", kind)
			}
		})
	}
}

// A folder may give way to a file between the look at it and its listing. The
// file is read then, although the listing found no folder.
func TestAFileInPlaceOfTheFolderToListIsRead(t *testing.T) {
	for _, change := range []struct{ folder, notice string }{
		{"refs/tags/v1", "refs/tags/v1"},
		{"refs/heads/new", "refs"},
		{"logs/refs", "logs"},
	} {
		f := newRepositoryFixture(t)
		main, _ := f.repository(t, 1, 0)
		refs := f.checkout(main)
		in := func(name string) string { return filepath.Join(main, ".git", filepath.FromSlash(name)) }
		makeDir(t, in(change.folder))
		f.listing = func(folder string) {
			if folder == in(change.folder) {
				testutil.FailErr(t, "remove folder", os.RemoveAll(folder))
				testutil.FailErr(t, "write file", os.WriteFile(folder, []byte("new\n"), 0o600))
			}
		}
		refs.repository.observe(t.Context(), fsnotify.Event{Name: in(change.notice), Op: fsnotify.Create})
		if kind := takeChange(refs); kind == 0 || !refs.complete() {
			t.Errorf("%s: reported %d, complete %t", change.folder, kind, refs.complete())
		}
	}
}

// Callers that wait for the same look at a root get one between them. A caller
// that asks once a look has begun may know of a newer change and gets its own.
func TestCallersAtOnceShareOneLook(t *testing.T) {
	f := newRepositoryFixture(t)
	main, _ := f.repository(t, 1, 0)
	entry := filepath.Join(main, ".git")
	f.failReads(func(path string) bool { return path == entry })
	refs := f.checkout(main)
	if refs.complete() {
		t.Fatal("a root whose .git entry cannot be read was reported as watched")
	}
	looksOf := func(work func()) int {
		f.looks = 0
		work()
		return f.looks
	}
	alone := looksOf(func() { compareUnwatched(t.Context(), []*refObserver{refs}) })
	together := looksOf(func() {
		asked := refs.asked
		refs.looking.Lock()
		var callers sync.WaitGroup
		for i := range 8 {
			callers.Go(func() {
				if i%2 == 0 {
					refs.arm(t.Context())
				} else {
					compareUnwatched(t.Context(), []*refObserver{refs})
				}
			})
		}
		testutil.WaitFor(t, "every caller asked", func() bool {
			refs.mu.Lock()
			defer refs.mu.Unlock()
			return refs.asked == asked+8
		})
		refs.looking.Unlock()
		callers.Wait()
	})
	if alone == 0 || together != alone {
		t.Errorf("one caller looked %d times, eight at once %d times", alone, together)
	}
	f.failReads(nil)
	compareUnwatched(t.Context(), []*refObserver{refs})
	if !refs.complete() || refs.repository == nil {
		t.Error("the repository is not followed once its entry can be read")
	}
}

// What a failed read leaves unknown is compared with the last state that was
// read, and forgotten once the file or its folder is gone.
func TestAFailedReadKeepsTheLastState(t *testing.T) {
	f := newRepositoryFixture(t)
	main, _ := f.repository(t, 1, 0)
	refs := f.checkout(main)
	folder := filepath.Join(main, ".git", "refs", "remotes", "origin", "team-0")
	topic := filepath.Join(folder, "topic")
	fail := func() {
		f.failReads(func(path string) bool { return pathWithin(folder, path) })
		refs.repository.compareAll(t.Context())
		if kind := takeChange(refs); kind != 0 || refs.complete() {
			t.Fatalf("a failed read: reported %d, complete %t", kind, refs.complete())
		}
		f.failReads(nil)
	}
	fail()
	refs.repository.observe(t.Context(), fsnotify.Event{Name: topic, Op: fsnotify.Write})
	refs.repository.compareUnwatched(t.Context())
	if kind := takeChange(refs); kind != 0 || !refs.complete() {
		t.Errorf("an unchanged branch: reported %d, complete %t", kind, refs.complete())
	}
	fail()
	testutil.FailErr(t, "remove folder", os.RemoveAll(folder))
	refs.repository.observe(t.Context(), fsnotify.Event{Name: folder, Op: fsnotify.Remove})
	if kind := takeChange(refs); kind != RefsChanged || !refs.complete() {
		t.Errorf("a removed folder: reported %d, complete %t", kind, refs.complete())
	}
}

// Git may put branch a in the place of branch a/b and back. Neither leaves
// anything unread.
func TestABranchMayTakeThePlaceOfAFolder(t *testing.T) {
	f := newRepositoryFixture(t)
	main, _ := f.repository(t, 1, 0)
	refs := f.checkout(main)
	branch := filepath.Join(main, ".git", "refs", "heads", "a")
	nested := filepath.Join(branch, "b")
	for _, file := range []string{nested, branch, nested} {
		testutil.FailErr(t, "remove branch", os.RemoveAll(branch))
		makeDir(t, filepath.Dir(file))
		testutil.FailErr(t, "write branch", os.WriteFile(file, []byte("moved\n"), 0o600))
		refs.repository.compareAll(t.Context())
		if kind := takeChange(refs); kind != HeadMoved || !refs.complete() {
			t.Errorf("%s: reported %d, complete %t", file, kind, refs.complete())
		}
	}
}

// Opening a checkout may find a change of another one. Observers ask for the
// watch and take locks that a caller of Ensure holds, so Ensure itself reports
// nothing.
func TestOpeningACheckoutReportsAnotherOnesChangeOutsideEveryLock(t *testing.T) {
	t.Cleanup(func() { ResetDebouncerForTest(context.Background()) })
	main, linked := newRepositoryFixture(t).repository(t, 1, 1)
	r := newWatcherRegistry()
	t.Cleanup(r.CloseAll)
	r.repositories = newRepositoryWatches(r.maxDirs, r.budget, &r.work)
	opened := 0
	r.repositories.open = func(folder string) (PlatformWatcher, error) {
		if opened++; opened == 1 {
			return nil, errors.New("stream refused")
		}
		return openPlatformWatcher(folder)
	}
	r.Ensure(t.Context(), main)
	gitComplete := func() bool {
		r.mu.Lock()
		w := r.byDir[main]
		r.mu.Unlock()
		return w.refs.complete()
	}
	if gitComplete() {
		t.Fatal("a repository without a stream counts as watched")
	}
	testutil.FailErr(t, "write index", os.WriteFile(filepath.Join(main, ".git", "index"), []byte("staged"), 0o600))
	answers := make(chan bool, 16)
	t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) {
		inEnsure := strings.Contains(string(debug.Stack()), "(*watcherRegistry).Ensure(")
		if ev.Kind == IndexChanged && ev.ProjectDir == main && !inEnsure {
			answers <- gitComplete()
		}
	}))
	r.Ensure(t.Context(), linked[0])
	r.mu.Lock()
	opening := r.byDir[linked[0]]
	r.mu.Unlock()
	// The opened root's loop reports what joining found before it ends the startup.
	testutil.WaitFor(t, "the linked checkout has started", func() bool { return !opening.isStarting() })
	if len(answers) != 1 {
		t.Fatalf("the changed index was reported %d times outside Ensure, want once", len(answers))
	}
	if !<-answers {
		t.Error("the observer saw the repository without a watch")
	}
}

// A checkout that closes, or is replaced, after it acquired the watch and
// before it joined leaves nothing behind.
func TestACheckoutThatClosesBeforeItJoinsLeavesNoMember(t *testing.T) {
	for _, replaced := range []bool{false, true} {
		f := newRepositoryFixture(t)
		const budget = 64
		f.watches.budget = descriptors.NewWatchRegistrations(budget)
		main, linked := f.repository(t, 1, 1)
		first := f.checkout(main)
		spent := f.watches.spentForTest()

		late := &refObserver{root: linked[0], repositories: f.watches, work: &f.work}
		repository, _ := late.attach(late.read().surfaces)
		late.close()
		members := map[*refObserver]struct{}{first: {}}
		if replaced {
			members[f.checkout(linked[0])] = struct{}{}
			spent = f.watches.spentForTest()
		}
		if changes := repository.join(t.Context(), late); len(changes) != 0 {
			t.Errorf("replaced %t: a closed checkout reported %d changes", replaced, len(changes))
		}
		if !maps.Equal(repository.readers, members) || f.watches.spentForTest() != spent {
			t.Errorf("replaced %t: %d members and %d registrations, want %d and %d",
				replaced, len(repository.readers), f.watches.spentForTest(), len(members), spent)
		}
		for member := range members {
			member.close()
		}
		if len(f.watches.byFolder) != 0 {
			t.Errorf("replaced %t: the watch outlived its last checkout", replaced)
		}
		assertAvailableWatchBudget(t, f.watches.budget, budget)
	}
}

// The folder of an open linked checkout may be replaced before the notice about
// it is handled. Its index and logs are followed again.
func TestAReplacedLinkedCheckoutIsFollowedAgain(t *testing.T) {
	f := newRepositoryFixture(t)
	_, linked := f.repository(t, 1, 1)
	refs := f.checkout(linked[0])
	reported := 0
	t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) {
		if ev.Kind == IndexChanged && ev.ProjectDir == linked[0] {
			reported++
		}
	}))
	admin, logs := refs.surfaces.gitDir, refs.surfaces.logs()
	before := f.added[logs]
	aside := filepath.Join(filepath.Dir(linked[0]), "aside")
	testutil.FailErr(t, "move checkout folder", os.Rename(admin, aside))
	testutil.FailErr(t, "restore checkout folder", os.Rename(aside, admin))
	testutil.FailErr(t, "write index", os.WriteFile(refs.surfaces.index(), []byte("staged"), 0o600))
	refs.repository.observe(t.Context(), fsnotify.Event{Name: admin, Op: fsnotify.Remove})
	if reported != 1 {
		t.Errorf("the index written in between was reported %d times, want once", reported)
	}
	if f.added[logs] == before {
		t.Error("the logs of the new folder have no watch")
	}
}

// Only the loop of the current stream answers settle, also while the loop of
// the stream before it still runs.
func TestSettleWaitsForTheCurrentStream(t *testing.T) {
	f := newRepositoryFixture(t)
	main, _ := f.repository(t, 1, 0)
	refs := f.checkout(main)
	repository := refs.repository
	repository.mu.Lock()
	previous, drains := repository.stream, repository.drains
	repository.lost = true
	repository.mu.Unlock()
	repository.compareUnwatched(t.Context())
	stop, ended := make(chan struct{}), make(chan struct{})
	go func() { defer close(ended); repository.loop(t.Context(), previous, stop, drains) }()
	t.Cleanup(func() { close(stop); <-ended })
	head := filepath.Join(main, ".git", "HEAD")
	for i := range 100 {
		testutil.FailErr(t, "switch branch", os.WriteFile(head, fmt.Appendf(nil, "ref: refs/heads/%d\n", i), 0o600))
		f.stream.events <- fsnotify.Event{Name: head, Op: fsnotify.Write}
		repository.settle(t.Context())
		if takeChange(refs) != HeadMoved {
			t.Fatalf("settle %d returned before the switched branch was compared", i)
		}
	}
}

// When removal events are lost under a full watch budget, comparison releases
// confirmed-gone folders before taking new ones, while unreadable folders keep
// their registration.
func TestLostRemovalsFreeWatchBudgetForNewFolders(t *testing.T) {
	f := newRepositoryFixture(t)
	main, _ := f.repository(t, 2, 0)
	refs := f.checkout(main)
	repository := refs.repository
	repository.mu.Lock()
	fullDirs := len(repository.folders)
	repository.mu.Unlock()
	f.watches.maxDirs = fullDirs

	remotes := filepath.Join(main, ".git", "refs", "remotes", "origin")
	gone := filepath.Join(remotes, "team-0")
	unreadable := filepath.Join(remotes, "team-1")
	added := filepath.Join(remotes, "team-2")
	addedTopic := filepath.Join(added, "topic")

	// Lose the removal of team-0 and creation of team-2, and make team-1 unreadable.
	testutil.FailErr(t, "remove old remote folder", os.RemoveAll(gone))
	testutil.FailErr(t, "create new remote folder", os.MkdirAll(added, 0o700))
	testutil.FailErr(t, "write new remote ref", os.WriteFile(addedTopic, []byte(strings.Repeat("c", 40)+"\n"), 0o600))
	f.failReads(func(path string) bool { return path == unreadable })

	f.stream.errors <- fsnotify.ErrEventOverflow
	repository.settle(t.Context())
	if got := takeChange(refs); got != RefsChanged {
		t.Fatalf("overflow comparison reported %v, want RefsChanged", got)
	}
	if repository.follows(gone) {
		t.Errorf("confirmed-gone folder %s kept its registration after overflow", gone)
	}
	if !repository.follows(unreadable) {
		t.Errorf("unreadable folder %s lost its registration after overflow", unreadable)
	}
	if !repository.follows(added) {
		t.Fatalf("new folder %s was not followed after confirmed-gone folder was released", added)
	}

	// Clear the read failure so team-1 is readable again; a write in team-2 is
	// noticed from its watch without any status read (Ensure).
	f.failReads(nil)
	testutil.FailErr(t, "update new remote ref", os.WriteFile(addedTopic, []byte(strings.Repeat("d", 40)+"\n"), 0o600))
	f.stream.events <- fsnotify.Event{Name: addedTopic, Op: fsnotify.Write}
	repository.settle(t.Context())
	if got := takeChange(refs); got != RefsChanged {
		t.Fatalf("change in new folder reported %v, want RefsChanged", got)
	}
}

// Packing an unchanged branch or remote ref into packed-refs and removing its
// loose file does not report HeadMoved or RefsChanged, while a real value
// change in either representation is reported.
func TestPackingAnUnchangedRefReportsNoChange(t *testing.T) {
	f := newRepositoryFixture(t)
	main, _ := f.repository(t, 1, 0)
	refs := f.checkout(main)
	repository := refs.repository

	gitDir := filepath.Join(main, ".git")
	packed := filepath.Join(gitDir, "packed-refs")
	looseHead := filepath.Join(gitDir, "refs", "heads", "main")
	looseRemote := filepath.Join(gitDir, "refs", "remotes", "origin", "team-0", "topic")
	headOID := strings.Repeat("a", 40)
	remoteOID := strings.Repeat("b", 40)
	nextHeadOID := strings.Repeat("c", 40)
	stalePackedOID := strings.Repeat("d", 40)
	tagOID := strings.Repeat("e", 40)

	// Pack unchanged refs/heads/main and refs/remotes/origin/team-0/topic.
	packedBody := fmt.Sprintf("# pack-refs with: peeled fully-peeled sorted\n%s refs/heads/main\n%s refs/remotes/origin/team-0/topic\n", headOID, remoteOID)
	testutil.FailErr(t, "write packed-refs", os.WriteFile(packed, []byte(packedBody), 0o600))
	f.stream.events <- fsnotify.Event{Name: packed, Op: fsnotify.Create}
	repository.settle(t.Context())
	if got := takeChange(refs); got != 0 {
		t.Fatalf("writing packed-refs for unchanged loose refs reported %v, want none", got)
	}

	testutil.FailErr(t, "remove packed loose branch", os.Remove(looseHead))
	f.stream.events <- fsnotify.Event{Name: looseHead, Op: fsnotify.Remove}
	testutil.FailErr(t, "remove packed loose remote", os.Remove(looseRemote))
	f.stream.events <- fsnotify.Event{Name: looseRemote, Op: fsnotify.Remove}
	repository.settle(t.Context())
	if got := takeChange(refs); got != 0 {
		t.Fatalf("removing loose files after packing reported %v, want none", got)
	}

	// Moving the now-packed branch to a new loose OID reports HeadMoved.
	testutil.FailErr(t, "write new loose branch", os.WriteFile(looseHead, []byte(nextHeadOID+"\n"), 0o600))
	f.stream.events <- fsnotify.Event{Name: looseHead, Op: fsnotify.Create}
	repository.settle(t.Context())
	if got := takeChange(refs); got != HeadMoved {
		t.Fatalf("updating packed branch via loose file reported %v, want HeadMoved", got)
	}

	// Changing packed-refs for a branch shadowed by a loose file reports no change.
	shadowedBody := fmt.Sprintf("%s refs/heads/main\n%s refs/remotes/origin/team-0/topic\n", stalePackedOID, remoteOID)
	testutil.FailErr(t, "rewrite shadowed packed-refs", os.WriteFile(packed, []byte(shadowedBody), 0o600))
	f.stream.events <- fsnotify.Event{Name: packed, Op: fsnotify.Write}
	repository.settle(t.Context())
	if got := takeChange(refs); got != 0 {
		t.Fatalf("changing shadowed packed branch reported %v, want none", got)
	}

	// Adding a new packed tag reports RefsChanged (not HeadMoved).
	withTagBody := shadowedBody + fmt.Sprintf("%s refs/tags/v1\n^%s\n", tagOID, nextHeadOID)
	testutil.FailErr(t, "add packed tag", os.WriteFile(packed, []byte(withTagBody), 0o600))
	f.stream.events <- fsnotify.Event{Name: packed, Op: fsnotify.Write}
	repository.settle(t.Context())
	if got := takeChange(refs); got != RefsChanged {
		t.Fatalf("adding a packed tag reported %v, want RefsChanged", got)
	}
}
