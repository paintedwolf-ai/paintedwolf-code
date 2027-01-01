package checkpoint

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
)

// testGit is a GitReader from functions.
type testGit struct {
	before func(context.Context) error
	finish func() (PrivateGitSnapshot, error)
}

func (g testGit) BeforeHold(ctx context.Context) error {
	if g.before == nil {
		return nil
	}
	return g.before(ctx)
}

func (testGit) Hold(context.Context, []layeredfs.ChangeEntry) error { return nil }

func (g testGit) Finish(_ context.Context, keep bool) (PrivateGitSnapshot, error) {
	if !keep || g.finish == nil {
		return PrivateGitSnapshot{}, nil
	}
	return g.finish()
}

// Reading a repository holds the view for a moment. A checkpoint asked for meanwhile waits its turn, and
// neither fails at the hold of the other.
func TestACheckpointWaitsWhileAnotherReadsItsRepositories(t *testing.T) {
	dir := t.TempDir()
	trunk, backing := filepath.Join(dir, "trunk"), filepath.Join(dir, "backing")
	for _, d := range []string{trunk, backing} {
		testutil.FailErr(t, "make folder", os.Mkdir(d, 0o755))
	}
	core, err := layeredfs.New(layeredfs.Config{
		ViewID: "view", BackingDir: backing, Roots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: trunk, IsPrimary: true}},
	})
	testutil.FailErr(t, "open view", err)
	defer func() { _ = core.ReleaseView() }()
	store, err := NewStore(filepath.Join(dir, "store"))
	testutil.FailErr(t, "open store", err)
	pub, err := NewPublisher(PublisherConfig{Core: core, Store: store, WorkerID: "w", TaskID: "t", ProjectID: "p"})
	testutil.FailErr(t, "open publisher", err)

	reading, goOn := make(chan struct{}), make(chan struct{})
	read := func(wait func()) GitReader {
		return testGit{before: func(ctx context.Context) error {
			token, err := core.BeginCheckpointBarrier(ctx)
			if err != nil {
				return err
			}
			wait()
			return core.EndCheckpointBarrier(token)
		}}
	}
	publish := func(id string, git GitReader) <-chan error {
		done := make(chan error, 1)
		go func() {
			_, err := pub.Publish(t.Context(), PublishRequest{CheckpointID: id, Git: git})
			done <- err
		}()
		return done
	}
	first := publish("first", read(func() { close(reading); <-goOn }))
	<-reading
	second := publish("second", read(func() {}))
	for waiting := false; !waiting; runtime.Gosched() {
		select {
		case err := <-second:
			t.Fatalf("the second checkpoint did not wait: %v", err)
		default:
		}
		pub.mu.Lock()
		waiting = len(pub.queue) == 1
		pub.mu.Unlock()
	}
	close(goOn)
	testutil.FailErr(t, "first checkpoint", <-first)
	testutil.FailErr(t, "second checkpoint", <-second)
}
