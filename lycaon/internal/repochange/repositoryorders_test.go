//go:build !race

package repochange

import (
	"context"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/fsnotify/fsnotify"
	"github.com/lycaon/lycaon/internal/testutil"
)

// orderedPath is one kind of path that is read to follow a repository.
type orderedPath struct {
	name, path string
	// folder is what the path is, or will be when it is absent at the start.
	folder, absent bool
	// elsewhere is the content with which a pointer leads to another place that
	// exists: the folder of the other open linked checkout, or a second repository.
	elsewhere string
	// holds means the path decides which repository holds a folder.
	holds bool
}

var orderedPaths = []orderedPath{
	{name: "Git folder", path: "main/.git", folder: true, holds: true},
	{name: "pointer of a linked checkout", path: "side-0/.git", elsewhere: "gitdir: ../main/.git/worktrees/side-1\n", holds: true},
	{name: "common folder pointer", path: "main/.git/worktrees/side-0/commondir", elsewhere: "../../../../other/.git\n", holds: true},
	{name: "common folder pointer in the common folder", path: "main/.git/commondir", absent: true, elsewhere: "../../other/.git\n", holds: true},
	{name: "HEAD", path: "main/.git/HEAD"},
	{name: "packed refs", path: "main/.git/packed-refs", absent: true},
	{name: "index", path: "main/.git/index"},
	{name: "log", path: "main/.git/logs/HEAD"},
	{name: "branch log", path: "main/.git/logs/refs/heads/main"},
	{name: "stash log", path: "main/.git/logs/refs/stash", absent: true},
	{name: "folder of logs", path: "main/.git/logs", folder: true},
	{name: "folder of all refs", path: "main/.git/refs", folder: true},
	{name: "folder of branches", path: "main/.git/refs/heads", folder: true},
	{name: "branch", path: "main/.git/refs/heads/main"},
	{name: "new tag", path: "main/.git/refs/tags/v1", absent: true},
	{name: "folder of remote branches", path: "main/.git/refs/remotes/origin", folder: true},
	{name: "new folder of remote branches", path: "main/.git/refs/remotes/upstream", folder: true, absent: true},
	{name: "folder of linked checkouts", path: "main/.git/worktrees", folder: true},
	{name: "linked checkout", path: "main/.git/worktrees/side-0", folder: true},
	{name: "HEAD of a linked checkout", path: "main/.git/worktrees/side-0/HEAD"},
	{name: "index of a linked checkout", path: "main/.git/worktrees/side-0/index"},
	{name: "folder of logs of a linked checkout", path: "main/.git/worktrees/side-0/logs", folder: true},
}

type orderedStep struct{ change, noticed string }

const (
	fail, heal, replace, remove, lead = "unreadable", "readable", "replaced", "removed", "leads elsewhere"

	// A notice that is late arrives after the read of Git state that follows
	// its change.
	byNotice, byRead, byNoticeThenRead = "notice", "read", "notice, read"
)

// orders returns every sequence of up to length steps that change something.
func orders(length int, pointer, absent, failing bool) [][]orderedStep {
	if length == 0 {
		return nil
	}
	changes := []string{fail, replace, remove}
	if failing {
		changes[0] = heal
	}
	if absent {
		changes = changes[:2]
	}
	if pointer {
		changes = append(changes, lead)
	}
	var sequences [][]orderedStep
	for _, change := range changes {
		for _, noticed := range []string{byNotice, byRead, byNoticeThenRead} {
			first := []orderedStep{{change, noticed}}
			sequences = append(sequences, first)
			nowAbsent := change == remove || absent && change != replace && change != lead
			nowFailing := change == fail || failing && change != heal
			for _, rest := range orders(length-1, pointer, nowAbsent, nowFailing) {
				sequences = append(sequences, slices.Concat(first, rest))
			}
		}
	}
	return sequences
}

// orderedRun is one repository with its main checkout, a folder inside that and
// its linked checkouts open.
type orderedRun struct {
	*repositoryFixture
	orderedPath
	content   int
	registry  *watcherRegistry
	checkouts []*refObserver
	// late holds the events of changes that only a read of Git state followed.
	late []func()
}

// follows returns who the platform would tell about the path now.
func (r *orderedRun) follows() []func(fsnotify.Op) {
	var told []func(fsnotify.Op)
	for _, checkout := range r.checkouts {
		if r.path == filepath.Join(checkout.root, ".git") {
			told = append(told, func(fsnotify.Op) { checkout.arm(r.t.Context()) })
		}
	}
	for _, folder := range slices.Sorted(maps.Keys(r.watches.byFolder)) {
		repository := r.watches.byFolder[folder]
		// A recursive stream opens on the shared repository and can add
		// other roots when a checkout points to storage elsewhere.
		seen := slices.ContainsFunc(repository.stream.WatchList(), func(root string) bool {
			if r.watches.recursive {
				return pathWithin(root, r.path)
			}
			return root == filepath.Dir(r.path) || root == r.path
		})
		if seen {
			told = append(told, func(op fsnotify.Op) {
				repository.observe(r.t.Context(), fsnotify.Event{Name: r.path, Op: op})
			})
		}
	}
	return told
}

// step reports whether the sequence differs from the same one with another way
// of noticing: a read may have nothing to do, a notice may reach nobody, and a
// late notice comes at once when the sequence ends.
func (r *orderedRun) step(step orderedStep, last bool) (differs bool) {
	told := r.follows()
	silent := len(told) == 0 && len(r.late) == 0
	if silent && step.noticed == byNoticeThenRead {
		return false
	}
	_, err := os.Lstat(r.path)
	existed := err == nil
	ops := []fsnotify.Op{fsnotify.Chmod}
	switch step.change {
	case fail:
		r.failReads(func(path string) bool { return pathWithin(r.path, path) })
	case heal:
		r.failReads(nil)
	default:
		ops = []fsnotify.Op{fsnotify.Remove}
		testutil.FailErr(r.t, "remove path", os.RemoveAll(r.path))
		switch step.change {
		case replace:
			ops = append(ops, fsnotify.Create)
			r.folder = !r.folder
			r.write()
		case lead:
			ops = append(ops, fsnotify.Create)
			r.folder = false
			testutil.FailErr(r.t, "write pointer", os.WriteFile(r.path, []byte(r.elsewhere), 0o600))
		}
	}
	notify := func() {
		for i, op := range ops {
			// Nothing tells about a path that was not there.
			if existed || i > 0 {
				for _, tell := range told {
					tell(op)
				}
			}
		}
	}
	if step.noticed == byRead {
		if len(told) > 0 {
			r.late = append(r.late, notify)
		}
	} else {
		r.settle()
		notify()
	}
	if step.noticed == byNotice {
		return true
	}
	return r.read() || step.noticed == byRead && !last && !silent
}

func (r *orderedRun) write() {
	r.content++
	files := []string{r.path}
	if r.folder {
		files = []string{filepath.Join(r.path, "HEAD"), filepath.Join(r.path, "inside", "HEAD")}
	}
	for _, file := range files {
		makeDir(r.t, filepath.Dir(file))
		testutil.FailErr(r.t, "write file", os.WriteFile(file, fmt.Appendf(nil, "content %d\n", r.content), 0o600))
	}
}

func (r *orderedRun) settle() {
	for _, notify := range r.late {
		notify()
	}
	r.late = nil
}

// read is what reading Git status of every checkout does first, and reports
// whether it could matter. Nobody reads the status of the folder inside one.
func (r *orderedRun) read() (matters bool) {
	type look struct {
		layout     layoutState
		repository *repositoryRefs
		surfaces   refSurfaces
	}
	looks := func() (found []look) {
		for _, checkout := range r.checkouts {
			found = append(found, look{checkout.layout, checkout.repository, checkout.surfaces})
		}
		return found
	}
	before := looks()
	for _, checkout := range r.checkouts {
		if !isInside(checkout) {
			matters = matters || !checkout.complete()
			r.registry.compareUnwatchedGit(r.t.Context(), checkout.root)
		}
	}
	return matters || !slices.Equal(before, looks())
}

func isInside(checkout *refObserver) bool { return filepath.Base(checkout.root) == "inside" }

// knownState is what a checkout holds about Git.
func knownState(checkout *refObserver) string {
	repository, followed := checkout.watched()
	if !followed {
		return "no repository"
	}
	var known strings.Builder
	fmt.Fprintf(&known, "%+v\n", checkout.surfaces)
	for _, files := range []refFiles{repository.files, checkout.files} {
		for _, path := range slices.Sorted(maps.Keys(files.states)) {
			fmt.Fprintf(&known, "%s %v\n", path, files.states[path])
		}
	}
	return known.String()
}

// difference names the paths two states disagree about.
func difference(known, fresh string) string {
	var differ []string
	for from, lines := range map[string][2]string{"known": {known, fresh}, "fresh": {fresh, known}} {
		for line := range strings.Lines(lines[0]) {
			if !strings.Contains(lines[1], line) {
				name, _, _ := strings.Cut(line, " {{")
				differ = append(differ, from+": "+strings.TrimSpace(name))
			}
		}
	}
	slices.Sort(differ)
	return strings.Join(differ, "\n")
}

// freshState is what a watch that starts now finds.
type freshState struct {
	known            string
	complete, failed bool
}

// fresh reads everything again.
func (r *orderedRun) fresh() (found []freshState) {
	f := newRepositoryFixture(r.t)
	f.watches.recursive = r.watches.recursive
	opened := make([]*refObserver, 0, len(r.checkouts))
	defer func() {
		for _, refs := range opened {
			refs.close()
		}
	}()
	for _, checkout := range r.checkouts {
		refs := &refObserver{root: checkout.root, repositories: f.watches, work: &f.work}
		refs.arm(r.t.Context())
		opened = append(opened, refs)
		found = append(found, freshState{known: knownState(refs), complete: refs.complete(), failed: refs.lookFailed()})
	}
	return found
}

// Whatever happens to a path that is read to follow a repository, and in which
// order it is noticed: complete coverage means that the last known state is what
// a fresh reading finds. Once everything can be read, one read of Git state
// makes the coverage complete again and reports a difference from the start.
func TestCompleteCoverageMeansAFreshReadingFindsTheSame(t *testing.T) {
	t.Parallel()
	const steps = 3
	var mu sync.Mutex
	reports := map[string]int{}
	t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) {
		mu.Lock()
		defer mu.Unlock()
		reports[ev.ProjectDir]++
	}))
	// reported counts the reports for a root since the last call.
	reported := func(root string) int {
		mu.Lock()
		defer mu.Unlock()
		count := reports[root]
		delete(reports, root)
		return count
	}
	for _, path := range orderedPaths {
		for _, watch := range []string{"recursive", "by folder", "refused"} {
			t.Run(path.name+" "+watch, func(t *testing.T) {
				t.Parallel()
				tree := newOrderedTree(t, path)
				var repeated []orderedStep
				for _, sequence := range orders(steps, path.elsewhere != "", path.absent, false) {
					if len(repeated) > 0 && len(sequence) >= len(repeated) && slices.Equal(sequence[:len(repeated)], repeated) {
						continue
					}
					repeated = sequence[:runOrder(t, tree, watch, sequence, reported)]
					if t.Failed() {
						return
					}
				}
			})
		}
	}
}

// orderedTree is the repository on disk that all sequences of one path share.
type orderedTree struct {
	orderedPath
	// roots are the folders to open.
	roots []string
	// original holds the files at and below the path.
	original map[string][]byte
	// found holds what a fresh reading finds after a series of changes. How they
	// were noticed is no matter to it.
	found map[string][]freshState
}

func newOrderedTree(t *testing.T, path orderedPath) orderedTree {
	t.Helper()
	main, roots := newRepositoryFixture(t).repository(t, 1, 2)
	if path.elsewhere == "" {
		roots = roots[:1]
	}
	roots = append(roots, main)
	if path.holds {
		roots = append(roots, makeDir(t, filepath.Join(main, "inside")))
	}
	base := filepath.Dir(main)
	other, _ := newRepositoryFixture(t).repository(t, 2, 0)
	testutil.FailErr(t, "place the second repository", os.Rename(other, filepath.Join(base, "other")))
	path.path = filepath.Join(base, filepath.FromSlash(path.path))
	makeDir(t, filepath.Dir(path.path))
	tree := orderedTree{orderedPath: path, roots: roots, original: map[string][]byte{}, found: map[string][]freshState{}}
	if !path.absent {
		testutil.FailErr(t, "keep the original", filepath.WalkDir(path.path, func(file string, entry fs.DirEntry, err error) error {
			if err == nil && !entry.IsDir() {
				tree.original[file], err = os.ReadFile(file)
			}
			return err
		}))
	}
	return tree
}

func (o orderedTree) restore(t *testing.T) {
	t.Helper()
	testutil.FailErr(t, "remove path", os.RemoveAll(o.path))
	for file, content := range o.original {
		makeDir(t, filepath.Dir(file))
		testutil.FailErr(t, "restore file", os.WriteFile(file, content, 0o600))
	}
}

// runOrder returns how many of the steps lead to a repetition of another
// sequence, or zero.
func runOrder(t *testing.T, tree orderedTree, watch string, sequence []orderedStep, reported func(root string) int) (repeated int) {
	t.Helper()
	tree.restore(t)
	f := newRepositoryFixture(t)
	f.watches.recursive = watch == "recursive"
	r := &orderedRun{repositoryFixture: f, orderedPath: tree.orderedPath, registry: &watcherRegistry{byDir: map[string]*worktreeWatcher{}}}
	if r.absent {
		r.folder = !r.folder
	}
	if watch == "refused" {
		folder := filepath.Dir(r.path)
		f.refuseFolders(func(path string) bool { return path == folder || path == r.path })
	}
	defer func() {
		for _, checkout := range r.checkouts {
			checkout.close()
		}
	}()
	for _, root := range tree.roots {
		w := &worktreeWatcher{root: root, refs: refObserver{root: root, repositories: f.watches, work: &f.work}}
		r.registry.byDir[root] = w
		r.checkouts = append(r.checkouts, &w.refs)
		w.refs.arm(t.Context())
	}
	start := make([]string, len(r.checkouts))
	for i, checkout := range r.checkouts {
		start[i] = knownState(checkout)
		takeChange(checkout)
		reported(checkout.root)
	}
	changes := ""
	for i, step := range sequence {
		last := i == len(sequence)-1
		if !r.step(step, last) {
			if last && step.noticed == byRead {
				// A longer sequence tells the late notice apart.
				return 0
			}
			return i + 1
		}
		changes += step.change + "\n"
	}
	r.settle()
	if tree.found[changes] == nil {
		tree.found[changes] = r.fresh()
	}
	compare := func(moment string, healed bool) {
		for i, truth := range tree.found[changes] {
			checkout := r.checkouts[i]
			got, want := knownState(checkout), truth.known
			switch {
			case truth.failed:
				// The path leads nowhere now, so the repository from before stays.
				if checkout.complete() {
					t.Errorf("%v, %s, %s: complete, but a fresh reading finds no answer", sequence, moment, checkout.root)
				}
			case (checkout.complete() || healed) && got != want:
				t.Errorf("%v, %s, %s: complete %t, but known and a fresh reading differ in\n%s", sequence, moment, checkout.root, checkout.complete(), difference(got, want))
			case healed && checkout.complete() != truth.complete:
				t.Errorf("%v, %s, %s: complete %t, a fresh watch %t", sequence, moment, checkout.root, checkout.complete(), truth.complete)
			case healed && want != start[i] && takeChange(checkout) == 0 && reported(checkout.root) == 0:
				t.Errorf("%v, %s, %s: nothing was reported", sequence, moment, checkout.root)
			}
		}
	}
	compare("after the last event", false)
	f.failReads(nil)
	f.refuseFolders(nil)
	r.read()
	compare("once all can be read", true)
	return 0
}
