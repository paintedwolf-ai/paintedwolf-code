//go:build darwin || linux

package recovery_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

// folderAnswerBound is only how long a hanging request holds up the report of it.
const folderAnswerBound = 4 * time.Minute

func mountedFolder(t *testing.T, cfg privategit.ManagerConfig) (mountedWorkflowHost, *privategit.Manager, *adapter.PreparedView, func(id string) *adapter.PreparedView) {
	t.Helper()
	return mountedProject(t, cfg, func(string) {})
}

// mountedProject mounts folders of a project that change has worked on.
func mountedProject(t *testing.T, cfg privategit.ManagerConfig, change func(trunk string)) (mountedWorkflowHost, *privategit.Manager, *adapter.PreparedView, func(id string) *adapter.PreparedView) {
	t.Helper()
	base := t.TempDir()
	trunk := filepath.Join(base, "project")
	testutil.FailErr(t, "project", os.Mkdir(trunk, 0o700))
	writeFile(t, filepath.Join(trunk, "tracked"), "original\n")
	gittest.InitCommit(t, trunk, "base")
	change(trunk)
	cfg.BackingDir = filepath.Join(base, "git")
	mgr, err := privategit.NewManager(cfg)
	testutil.FailErr(t, "manager", err)
	host := newMountedWorkflowHost()
	views := watchMountedViews(t, host.adapter)
	prepare := func(id string) *adapter.PreparedView {
		request := host.prepareRequest(base, trunk, id, mgr)
		request.WorkerID = "worker-" + id
		view, err := host.adapter.Prepare(t.Context(), request)
		testutil.FailErr(t, "prepare mount", err)
		views.track(t, view)
		return view
	}
	return host, mgr, prepare("folder"), prepare
}

func holdFolder(ctx context.Context, host mountedWorkflowHost, viewID string) error {
	_, release, err := host.adapter.CheckpointBarrier(ctx, viewID)
	if err != nil {
		return err
	}
	return release()
}

func useFolder(dir, name string) error {
	if _, err := os.ReadDir(dir); err != nil {
		return err
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(name), 0o600); err != nil {
		return err
	}
	_, err := os.ReadFile(path)
	return errors.Join(err, os.Remove(path))
}

// The worker's folder answers while its repository is made, however many commands wait for that.
func TestMountedFolderAnswersWhileItsRepositoryIsMade(t *testing.T) {
	testutil.SkipIfShort(t, "requires a kernel mount")
	entered, resume := make(chan struct{}), make(chan struct{})
	var enter, leave sync.Once
	host, _, view, _ := mountedFolder(t, privategit.ManagerConfig{CaptureAttemptHook: func(string, int) {
		enter.Do(func() { close(entered) })
		<-resume
	}})
	release := func() { leave.Do(func() { close(resume) }) }
	defer release()
	dir := view.PrimaryWorkPath
	var waiting sync.WaitGroup
	for range 64 {
		waiting.Go(func() { _, _ = os.Lstat(filepath.Join(dir, ".git", "HEAD")) })
	}
	<-entered

	used := make(chan error, 1)
	go func() {
		err := useFolder(dir, "written")
		if err == nil {
			err = holdFolder(t.Context(), host, view.ViewID)
		}
		used <- errors.Join(err, useFolder(dir, "written-after"))
	}()
	select {
	case err := <-used:
		testutil.FailErr(t, "use the folder", err)
	case <-time.After(folderAnswerBound):
		t.Error("the folder gave no answer while its repository was made")
	}
	release()
	waiting.Wait()
	gittest.Run(t, dir, "status")
}

// Commands, the host's own lookups, checkpoints and other workers' folders use one folder at once.
func TestMountedFolderAnswersAmongOtherWork(t *testing.T) {
	testutil.SkipIfShort(t, "requires several kernel mounts")
	host, mgr, view, prepare := mountedFolder(t, privategit.ManagerConfig{})
	dir := view.PrimaryWorkPath
	ctx, cancel := context.WithTimeout(t.Context(), folderAnswerBound)
	defer cancel()
	const rounds = 8
	clones := t.TempDir()
	var work sync.WaitGroup
	each := func(name string, do func(round int) error) {
		work.Go(func() {
			for round := range rounds {
				if ctx.Err() != nil {
					t.Errorf("%s: no answer", name)
					return
				}
				if err := do(round); err != nil {
					t.Errorf("%s, round %d: %v", name, round, err)
					return
				}
			}
		})
	}
	for command := range 4 {
		each("command", func(round int) error { return useFolder(dir, fmt.Sprintf("file-%d-%d", command, round)) })
		each("clone", func(round int) error {
			to := filepath.Join(clones, fmt.Sprintf("%d-%d", command, round))
			out, code, err := gitexec.Run(ctx, dir, []string{"clone", "--no-local", "--", dir, to}, gitexec.Opts{})
			if err == nil && code != 0 {
				err = fmt.Errorf("git clone: %s", out)
			}
			return err
		})
		each("write below .git", func(round int) error {
			folder := filepath.Join(dir, ".git", fmt.Sprintf("made-%d-%d", command, round))
			return errors.Join(os.Mkdir(folder, 0o700), os.Remove(folder))
		})
		each("host lookup", func(int) error {
			_, managed, err := privategit.WorkerViewFolder(mgr, dir, "worker-folder")
			if err == nil && !managed {
				err = errors.New("the worker's folder is unknown")
			}
			return err
		})
	}
	each("checkpoint", func(int) error {
		return holdFolder(ctx, host, view.ViewID)
	})
	for round := range 4 {
		other := prepare(fmt.Sprintf("other-%d", round))
		testutil.FailErr(t, "use another folder", useFolder(other.PrimaryWorkPath, "other"))
		testutil.FailErr(t, "release its repositories", mgr.ReleaseView(other.ViewID))
	}
	work.Wait()
}

// A mounted partial clone with all reachable objects present accepts Git commands over the mount.
func TestMountedPartialCloneWithAllObjectsPresent(t *testing.T) {
	testutil.SkipIfShort(t, "requires a kernel mount")
	base := t.TempDir()
	source := filepath.Join(base, "source")
	testutil.FailErr(t, "source", os.Mkdir(source, 0o700))
	writeFile(t, filepath.Join(source, "tracked"), "original\n")
	gittest.InitCommit(t, source, "base")
	gittest.Run(t, source, "config", "uploadpack.allowFilter", "true")

	clone := filepath.Join(base, "clone")
	gittest.Run(t, source, "-c", "protocol.file.allow=always", "clone", "-q", "--filter=blob:none", "file://"+source, clone)
	matches, err := filepath.Glob(filepath.Join(clone, ".git", "objects", "pack", "*.promisor"))
	testutil.FailErr(t, "glob promisor", err)
	if len(matches) == 0 {
		t.Fatalf("expected *.promisor in %s", clone)
	}

	mgr, err := privategit.NewManager(privategit.ManagerConfig{BackingDir: filepath.Join(base, "git")})
	testutil.FailErr(t, "manager", err)
	host := newMountedWorkflowHost()
	views := watchMountedViews(t, host.adapter)
	request := host.prepareRequest(base, clone, "partial", mgr)
	request.WorkerID = "worker-partial"
	view, err := host.adapter.Prepare(t.Context(), request)
	testutil.FailErr(t, "prepare mount", err)
	views.track(t, view)

	gotHead := strings.TrimSpace(git(t, view.PrimaryWorkPath, "rev-parse", "HEAD"))
	wantHead := strings.TrimSpace(gittest.Run(t, clone, "rev-parse", "HEAD"))
	if gotHead != wantHead {
		t.Fatalf("HEAD over mount = %q, want %q", gotHead, wantHead)
	}
	_ = git(t, view.PrimaryWorkPath, "status", "--porcelain")
}
