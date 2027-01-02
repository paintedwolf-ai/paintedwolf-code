package privategit

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func startFixture(t *testing.T, cfg ManagerConfig) (*Manager, *layeredfs.Core) {
	t.Helper()
	trunk := t.TempDir()
	testutil.FailErr(t, "file", os.WriteFile(filepath.Join(trunk, "file"), []byte("content\n"), 0o644))
	gittest.InitCommit(t, trunk, "base")
	cfg.BackingDir = t.TempDir()
	mgr, err := NewManager(cfg)
	testutil.FailErr(t, "manager", err)
	return mgr, newMountedViewWithManager(t, mgr, "start", trunk)
}

func inFolder(rel string) layeredfs.QualifiedPath {
	return layeredfs.QualifiedPath{RootID: "primary", Rel: rel}
}

func TestFolderRequestsDoNotRepeatAFailedStart(t *testing.T) {
	t.Parallel()
	var starts atomic.Int64
	var broken atomic.Bool
	broken.Store(true)
	mgr, core := startFixture(t, ManagerConfig{FailObjectImportHook: func(string, string) error {
		starts.Add(1)
		if broken.Load() {
			return errors.New("injected")
		}
		return nil
	}})
	var requests sync.WaitGroup
	for range 40 {
		requests.Go(func() {
			if _, err := core.Stat(inFolder(".git/HEAD")); !errors.Is(err, layeredfs.ErrGitPending) {
				t.Errorf("request of a repository that could not be made: %v", err)
			}
		})
	}
	requests.Wait()
	if got := starts.Load(); got != 1 {
		t.Fatalf("40 requests started the repository %d times", got)
	}
	broken.Store(false)
	_, err := mgr.InitRepo(t.Context(), "start", ".")
	testutil.FailErr(t, "the host's next operation", err)
	_, err = core.Stat(inFolder(".git/HEAD"))
	testutil.FailErr(t, "request afterwards", err)
}

// Once the host starts again, the last failure says nothing about the repository any more.
func TestFolderIsAnsweredWhileTheHostStartsAgain(t *testing.T) {
	t.Parallel()
	again, resume := make(chan struct{}), make(chan struct{})
	var starts atomic.Int64
	mgr, core := startFixture(t, ManagerConfig{FailObjectImportHook: func(string, string) error {
		if starts.Add(1) == 1 {
			return errors.New("injected")
		}
		close(again)
		<-resume
		return nil
	}})
	if _, err := core.Stat(inFolder(".git/HEAD")); !errors.Is(err, layeredfs.ErrGitPending) {
		t.Fatalf("request of a repository that could not be made: %v", err)
	}
	made := make(chan error, 1)
	go func() {
		_, err := mgr.InitRepo(t.Context(), "start", ".")
		made <- err
	}()
	<-again
	_, lookErr := core.LstatAttrs(inFolder(".git"))
	_, err := mgr.InterceptGitAccess("start", inFolder(".git/HEAD"), false)
	close(resume)
	testutil.FailErr(t, "look at .git", lookErr)
	var preparing *layeredfs.GitPreparingError
	if !errors.As(err, &preparing) {
		t.Fatalf("request while the host starts again: %v", err)
	}
	testutil.FailErr(t, "the host's start", <-made)
}

// A caller that gives up ends the work only for itself.
func TestStartGoesOnForTheOthersWhoWait(t *testing.T) {
	t.Parallel()
	entered, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	mgr, core := startFixture(t, ManagerConfig{CaptureAttemptHook: func(string, int) {
		once.Do(func() { close(entered) })
		<-resume
	}})
	ctx, cancel := context.WithCancel(t.Context())
	first := make(chan error, 1)
	go func() {
		_, err := mgr.InitRepo(ctx, "start", ".")
		first <- err
	}()
	<-entered
	view, err := getManagedView(mgr, "start")
	testutil.FailErr(t, "view", err)
	start, err := view.joinStart(t.Context(), mgr, ".", startForFolder)
	testutil.FailErr(t, "join", err)
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled caller: %v", err)
	}
	close(resume)
	<-start.done
	testutil.FailErr(t, "start others waited for", start.err)
	_, err = core.Stat(inFolder(".git/HEAD"))
	testutil.FailErr(t, "request afterwards", err)
}

func TestReleaseEndsAStartAndItsWaiters(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{})
	var stopped atomic.Bool
	resume := make(chan struct{})
	mgr, core := startFixture(t, ManagerConfig{CaptureAttemptHook: func(string, int) {
		close(entered)
		<-resume
		stopped.Store(true)
	}})
	waiting := make(chan error, 1)
	go func() {
		_, err := core.Stat(inFolder(".git/HEAD"))
		waiting <- err
	}()
	<-entered
	testutil.FailErr(t, "release the folder", core.ReleaseView())
	if err := <-waiting; !errors.Is(err, layeredfs.ErrViewReleased) {
		t.Fatalf("request at the release: %v", err)
	}
	close(resume)
	testutil.FailErr(t, "release its repositories", mgr.ReleaseView("start"))
	if !stopped.Load() || mgr.Store().ActiveLeases() != 0 {
		t.Fatalf("after the release: start ended %v, leases %d", stopped.Load(), mgr.Store().ActiveLeases())
	}
}

// A client gives up on a request without an answer, so a server's request is not kept until the
// repository is made, and the folder that holds it stays the same object.
func TestEveryRequestIsAnsweredWhileTheRepositoryIsMade(t *testing.T) {
	t.Parallel()
	entered, resume := make(chan struct{}), make(chan struct{})
	var enter sync.Once
	mgr, _ := startFixture(t, ManagerConfig{CaptureAttemptHook: func(string, int) {
		enter.Do(func() { close(entered) })
		<-resume
	}})
	view, err := getManagedView(mgr, "start")
	testutil.FailErr(t, "view", err)
	core, err := layeredfs.New(layeredfs.Config{
		ViewID: "start", BackingDir: t.TempDir(), GitInterceptor: mgr,
		Roots:         []layeredfs.RootSpec{{ID: "primary", TrunkPath: view.trunkDir, IsPrimary: true}},
		MaxGitWaiters: 2, GitWait: time.Millisecond,
	})
	testutil.FailErr(t, "core", err)
	t.Cleanup(func() { testutil.FailErr(t, "release", core.ReleaseView()) })
	var requests sync.WaitGroup
	for range 8 {
		requests.Go(func() {
			var preparing *layeredfs.GitPreparingError
			if _, err := core.Stat(inFolder(".git/HEAD")); !errors.As(err, &preparing) {
				t.Errorf("request while the repository is made: %v", err)
			}
		})
	}
	<-entered
	requests.Wait()
	before, err := core.LstatAttrs(inFolder(".git"))
	testutil.FailErr(t, "look at .git", err)
	close(resume)
	_, err = mgr.InitRepo(t.Context(), "start", ".")
	testutil.FailErr(t, "repository", err)
	after, err := core.LstatAttrs(inFolder(".git"))
	testutil.FailErr(t, "look at .git afterwards", err)
	if before.StableID() != after.StableID() || before.Kind != after.Kind {
		t.Fatalf(".git became another object: %+v, then %+v", before, after)
	}
}
