package checkpoint

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
)

// testGit is a GitReader from functions.
type testGit struct {
	before func(context.Context) error
	hold   func(left []layeredfs.ChangeEntry)
	finish func() (PrivateGitSnapshot, error)
}

func (g testGit) BeforeHold(ctx context.Context) error {
	if g.before == nil {
		return nil
	}
	return g.before(ctx)
}

func (g testGit) Hold(_ context.Context, left []layeredfs.ChangeEntry) error {
	if g.hold != nil {
		g.hold(left)
	}
	return nil
}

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

// Writes wait while a checkpoint lists the changes. A clone below .git can have any size, and a checkpoint
// needs no digest of its files.
func TestACheckpointReadsNoGitFilesToListChanges(t *testing.T) {
	dir := t.TempDir()
	trunk, backing := filepath.Join(dir, "trunk"), filepath.Join(dir, "backing")
	for _, d := range []string{trunk, backing} {
		testutil.FailErr(t, "make folder", os.Mkdir(d, 0o755))
	}
	var read []string
	core, err := layeredfs.New(layeredfs.Config{
		ViewID: "view", BackingDir: backing, Roots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: trunk, IsPrimary: true}},
		GitAllowPassthrough: true,
		FaultHooks: &layeredfs.FaultHooks{WorkingFileHashReader: func(at layeredfs.QualifiedPath, r io.Reader) (io.Reader, error) {
			read = append(read, at.Rel)
			return r, nil
		}},
	})
	testutil.FailErr(t, "open view", err)
	defer func() { _ = core.ReleaseView() }()
	for _, rel := range []string{"tool", "tool/.git", "tool/.git/objects"} {
		_, err := core.Mkdir(layeredfs.QualifiedPath{RootID: "primary", Rel: rel}, 0o755)
		testutil.FailErr(t, "make folder", err)
	}
	for _, rel := range []string{"tool/made.txt", "tool/.git/HEAD", "tool/.git/objects/object"} {
		_, err := core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: rel}, []byte(rel), 0o644)
		testutil.FailErr(t, "write file", err)
	}
	store, err := NewStore(filepath.Join(dir, "store"))
	testutil.FailErr(t, "open store", err)
	// The adapters of real mounts snapshot the journal once their writes wait.
	acquire := func(ctx context.Context) (layeredfs.BarrierToken, func() error, error) {
		if _, err := core.SnapshotJournal(); err != nil {
			return layeredfs.BarrierToken{}, nil, err
		}
		token, err := core.BeginCheckpointBarrier(ctx)
		return token, func() error { return core.EndCheckpointBarrier(token) }, err
	}
	pub, err := NewPublisher(PublisherConfig{
		Core: core, Store: store, WorkerID: "w", TaskID: "t", ProjectID: "p", Callbacks: BarrierCallbacks{AcquireAdapterBarrier: acquire},
	})
	testutil.FailErr(t, "open publisher", err)
	var left []string
	_, err = pub.Publish(t.Context(), PublishRequest{CheckpointID: "first", Git: testGit{hold: func(changes []layeredfs.ChangeEntry) {
		for _, change := range changes {
			if change.Kind == layeredfs.EntryRegular {
				left = append(left, change.Path.Rel)
			}
		}
	}}})
	testutil.FailErr(t, "publish", err)
	if !slices.Equal(slices.Compact(read), []string{"tool/made.txt"}) {
		t.Errorf("read %v", read)
	}
	if !slices.Equal(left, []string{"tool/.git/HEAD", "tool/.git/objects/object"}) {
		t.Errorf("the repositories' reader got %v", left)
	}
}
