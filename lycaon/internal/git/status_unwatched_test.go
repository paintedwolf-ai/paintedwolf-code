package git_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
func TestStatusReadReportsUnwatchedRefs(t *testing.T) {
	repochangetest.Acquire(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve root", err)
	gitDir := filepath.Join(root, ".git")
	tag := filepath.Join(gitDir, "refs", "tags", "v1")
	testutil.FailErr(t, "make tag folder", os.MkdirAll(filepath.Dir(tag), 0o700))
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
	changed := make(chan struct{}, 4)
	t.Cleanup(repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
		if ev.ProjectDir == root && ev.Kind == repochange.RefsChanged {
			changed <- struct{}{}
		}
	}))
	failures <- errors.New("stream failed")
	testutil.WaitFor(t, "the repository is not watched", func() bool { return !repochange.Coverage(root).GitComplete })
	testutil.FailErr(t, "write tag", os.WriteFile(tag, []byte(strings.Repeat("c", 40)+"\n"), 0o600))
	_, err = cache.GetOrLoad(t.Context(), root, true)
	testutil.FailErr(t, "second read", err)
	testutil.Receive(t, "the new tag is reported", changed)
}
