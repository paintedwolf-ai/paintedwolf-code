package git_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

type fixedStatus struct{}

func (fixedStatus) Status(context.Context, string) (*git.GitStatus, error) {
	return &git.GitStatus{}, nil
}

func (fixedStatus) Log(context.Context, string, git.GitLogOpts) ([]git.GitCommit, error) {
	return nil, nil
}

// failingStream delivers no event, only the failures it is sent.
type failingStream struct{ failures chan error }

func (failingStream) Add(string) error                    { return nil }
func (failingStream) Remove(string) error                 { return nil }
func (failingStream) Close() error                        { return nil }
func (failingStream) WatchList() []string                 { return nil }
func (failingStream) HasWatch(string) bool                { return true }
func (failingStream) EventChannel() <-chan fsnotify.Event { return nil }
func (failingStream) ResyncChannel() <-chan struct{}      { return nil }
func (s failingStream) ErrorChannel() <-chan error        { return s.failures }

// Reading Git status reports what changed in a repository whose watch failed.
func TestStatusReadReportsUnwatchedGitFiles(t *testing.T) {
	repochangetest.Acquire(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve root", err)
	gitDir := filepath.Join(root, ".git")
	testutil.FailErr(t, "make Git folder", os.Mkdir(gitDir, 0o700))
	testutil.FailErr(t, "write HEAD", os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600))
	failures := make(chan error)
	factory := func(path string) repochange.PlatformWatcher {
		switch path {
		case root:
			return failingStream{}
		case gitDir:
			return failingStream{failures: failures}
		}
		return nil
	}
	previous := repochange.WatcherFactoryForTest.Swap(&factory)
	t.Cleanup(func() { repochange.WatcherFactoryForTest.Store(previous) })
	cache := git.NewStatusCache(fixedStatus{})
	_, err = cache.GetOrLoad(t.Context(), root, false)
	testutil.FailErr(t, "first read", err)
	t.Cleanup(func() { repochange.CloseRoot(root) })
	var changed atomic.Int32
	t.Cleanup(repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
		if ev.ProjectDir == root && ev.Kind == repochange.IndexChanged {
			changed.Add(1)
		}
	}))
	failures <- errors.New("stream failed")
	if status := repochange.SettleRootStatus(t.Context(), root, time.Minute); status != repochange.SettleQuiet {
		t.Fatalf("after the failure: settle %v", status)
	}
	testutil.FailErr(t, "write index", os.WriteFile(filepath.Join(gitDir, "index"), []byte("staged"), 0o600))
	_, err = cache.GetOrLoad(t.Context(), root, true)
	testutil.FailErr(t, "second read", err)
	if changed.Load() != 1 {
		t.Fatalf("the read reported %d changes, want the changed index", changed.Load())
	}
}

// Status is read for the top of a repository. The read also tells a project in a
// folder below the top that a repository came to hold it, or that it moved.
func TestStatusReadReachesAProjectBelowTheTop(t *testing.T) {
	repochangetest.Acquire(t)
	top, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve top", err)
	project := filepath.Join(top, "app")
	testutil.FailErr(t, "make project", os.Mkdir(project, 0o700))
	makeRepository := func(dir string) (index string) {
		testutil.FailErr(t, "make Git folder", os.MkdirAll(filepath.Join(dir, "refs", "heads"), 0o700))
		testutil.FailErr(t, "write HEAD", os.WriteFile(filepath.Join(dir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600))
		return filepath.Join(dir, "index")
	}
	repochange.EnsureRoot(t.Context(), project)
	t.Cleanup(func() { repochange.CloseRoot(project); repochange.CloseRoot(top) })
	cache := git.NewStatusCache(fixedStatus{})
	_, err = cache.GetOrLoad(t.Context(), project, true)
	testutil.FailErr(t, "read without a repository", err)
	changed := make(chan struct{}, 64)
	t.Cleanup(repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
		if ev.ProjectDir == project && ev.Kind == repochange.IndexChanged {
			changed <- struct{}{}
		}
	}))
	entry, aside := filepath.Join(top, ".git"), filepath.Join(top, "aside")
	for _, held := range []struct {
		name string
		by   func() (index string)
	}{
		{"a new repository above", func() string { return makeRepository(entry) }},
		{"a pointer to another one", func() string {
			index := makeRepository(aside)
			testutil.FailErr(t, "remove repository", os.RemoveAll(entry))
			testutil.FailErr(t, "write pointer", os.WriteFile(entry, []byte("gitdir: aside\n"), 0o600))
			return index
		}},
	} {
		index := held.by()
		_, err = cache.GetOrLoad(t.Context(), top, true)
		testutil.FailErr(t, held.name+": read status of the top", err)
		if len(changed) == 0 {
			t.Fatalf("%s: the project was not told", held.name)
		}
		for len(changed) > 0 {
			<-changed
		}
		testutil.FailErr(t, "write index", os.WriteFile(index, []byte("staged"), 0o600))
		testutil.Receive(t, held.name+": a changed index is reported", changed)
	}
}
