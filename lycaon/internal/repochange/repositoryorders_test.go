//go:build !race

package repochange

import (
	"context"
	"fmt"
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
}

var orderedPaths = []orderedPath{
	{name: "Git folder", path: "main/.git", folder: true},
	{name: "pointer of a linked checkout", path: "side-0/.git"},
	{name: "common folder pointer", path: "main/.git/worktrees/side-0/commondir"},
	{name: "common folder pointer in the common folder", path: "main/.git/commondir", absent: true},
	{name: "HEAD", path: "main/.git/HEAD"},
	{name: "packed refs", path: "main/.git/packed-refs", absent: true},
	{name: "index", path: "main/.git/index"},
	{name: "log", path: "main/.git/logs/HEAD"},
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
	fail, heal, replace, remove = "unreadable", "readable", "replaced", "removed"

	// A notice that is late arrives after the read of Git state that follows
	// its change.
	byNotice, byRead, byNoticeThenRead = "notice", "read", "notice, read"
)

// orders returns every sequence of up to length steps that change something.
func orders(length int, absent, failing bool) [][]orderedStep {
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
	var sequences [][]orderedStep
	for _, change := range changes {
		for _, noticed := range []string{byNotice, byRead, byNoticeThenRead} {
			first := []orderedStep{{change, noticed}}
			sequences = append(sequences, first)
			nowAbsent := change == remove || absent && change != replace
			nowFailing := change == fail || failing && change != heal
			for _, rest := range orders(length-1, nowAbsent, nowFailing) {
				sequences = append(sequences, slices.Concat(first, rest))
			}
		}
	}
	return sequences
}

// orderedRun is one repository with a main and a linked checkout open.
type orderedRun struct {
	*repositoryFixture
	path      string
	folder    bool
	content   int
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
		seen := pathWithin(folder, r.path)
		if !r.watches.recursive {
			seen = repository.follows(filepath.Dir(r.path)) || repository.follows(r.path)
		}
		if seen {
			told = append(told, func(op fsnotify.Op) {
				repository.observe(r.t.Context(), fsnotify.Event{Name: r.path, Op: op})
			})
		}
	}
	return told
}

func (r *orderedRun) step(step orderedStep) {
	told := r.follows()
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
		if step.change == replace {
			ops = append(ops, fsnotify.Create)
			r.folder = !r.folder
			r.write()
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
		r.late = append(r.late, notify)
	} else {
		r.settle()
		notify()
	}
	if step.noticed != byNotice {
		r.read()
	}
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

// read is what reading Git status does first.
func (r *orderedRun) read() {
	for _, checkout := range r.checkouts {
		if !checkout.complete() {
			checkout.compareUnwatched(r.t.Context())
		}
	}
}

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

// fresh reads everything again, as a watch that starts now does.
func (r *orderedRun) fresh() []*refObserver {
	f := newRepositoryFixture(r.t)
	f.watches.recursive = r.watches.recursive
	var checkouts []*refObserver
	for _, checkout := range r.checkouts {
		refs := &refObserver{root: checkout.root, repositories: f.watches, work: &f.work}
		refs.arm(r.t.Context())
		checkouts = append(checkouts, refs)
	}
	return checkouts
}

// Whatever happens to a path that is read to follow a repository, and in which
// order it is noticed: complete coverage means that the last known state is what
// a fresh reading finds. Once everything can be read, one read of Git state
// makes the coverage complete again and reports a difference from the start.
func TestCompleteCoverageMeansAFreshReadingFindsTheSame(t *testing.T) {
	const steps = 3
	var mu sync.Mutex
	reported := map[string]int{}
	t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) {
		mu.Lock()
		defer mu.Unlock()
		reported[ev.ProjectDir]++
	}))
	for _, path := range orderedPaths {
		for _, watch := range []string{"recursive", "by folder", "refused"} {
			t.Run(path.name+" "+watch, func(t *testing.T) {
				t.Parallel()
				for _, sequence := range orders(steps, path.absent, false) {
					base := runOrder(t, path, watch, sequence, func(root string) bool {
						mu.Lock()
						defer mu.Unlock()
						return reported[root] > 0
					})
					testutil.FailErr(t, "remove folder", os.RemoveAll(base))
					if t.Failed() {
						return
					}
				}
			})
		}
	}
}

func runOrder(t *testing.T, path orderedPath, watch string, sequence []orderedStep, reported func(root string) bool) (base string) {
	t.Helper()
	f := newRepositoryFixture(t)
	f.watches.recursive = watch == "recursive"
	main, linked := f.repository(t, 1, 1)
	base = filepath.Dir(main)
	r := &orderedRun{repositoryFixture: f, path: filepath.Join(base, filepath.FromSlash(path.path)), folder: path.folder}
	if path.absent {
		r.folder = !path.folder
	}
	makeDir(t, filepath.Dir(r.path))
	if watch == "refused" {
		folder := filepath.Dir(r.path)
		f.refuseFolders(func(path string) bool { return path == folder || path == r.path })
	}
	for _, root := range append(linked, main) {
		refs := &refObserver{root: root, repositories: f.watches, work: &f.work}
		refs.arm(t.Context())
		defer refs.close()
		r.checkouts = append(r.checkouts, refs)
	}
	start := make([]string, len(r.checkouts))
	for i, checkout := range r.checkouts {
		start[i] = knownState(checkout)
	}
	for _, step := range sequence {
		r.step(step)
	}
	r.settle()
	compare := func(moment string, healed bool) {
		for i, truth := range r.fresh() {
			checkout := r.checkouts[i]
			got, want := knownState(checkout), knownState(truth)
			switch {
			case truth.lookFailed():
				// The path leads nowhere now, so the repository from before stays.
				if checkout.complete() {
					t.Errorf("%v, %s, %s: complete, but a fresh reading finds no answer", sequence, moment, checkout.root)
				}
			case (checkout.complete() || healed) && got != want:
				t.Errorf("%v, %s, %s: complete %t, but known and a fresh reading differ in\n%s", sequence, moment, checkout.root, checkout.complete(), difference(got, want))
			case healed && checkout.complete() != truth.complete():
				t.Errorf("%v, %s, %s: complete %t, a fresh watch %t", sequence, moment, checkout.root, checkout.complete(), truth.complete())
			case healed && want != start[i] && takeChange(checkout) == 0 && !reported(checkout.root):
				t.Errorf("%v, %s, %s: nothing was reported", sequence, moment, checkout.root)
			}
			truth.close()
		}
	}
	compare("after the last event", false)
	f.failReads(nil)
	f.refuseFolders(nil)
	r.read()
	compare("once all can be read", true)
	return base
}
