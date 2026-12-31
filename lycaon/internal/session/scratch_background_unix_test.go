//go:build darwin || linux

package session

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestReclaimMigratedScratchWaitsForBackgroundJob(t *testing.T) {
	f := newScratchFixture(t)
	ctx := t.Context()
	legacy, err := f.folders.Ensure(f.root.ID)
	testutil.FailErr(t, "prepare legacy chat scratch", err)
	testutil.FailErr(t, "write retained payload", os.WriteFile(filepath.Join(legacy.Scratch, "note"), []byte("retained"), 0600))
	testutil.FailErr(t, "migrate chat scratch", f.folders.MigrateLegacy(ctx))
	moved := f.dir(f.root.ID)
	orphan, err := f.folders.Ensure("orphan")
	testutil.FailErr(t, "prepare orphan", err)
	child, err := f.store.Sessions.CreateChild(ctx, f.unrelatedChat(t), api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "start unrelated worker", err)
	worker := f.toolContext(t, child).Host.SessionScratchDir
	turn := f.mgr.Runner.Execution.Prompt.Acquire(child.ID)
	turn.Lock()
	defer turn.Unlock()

	registry := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	registry.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
	t.Cleanup(func() { _ = registry.Lifecycle.Close(ctx) })
	f.mgr.SetBackgroundRegistry(registry)
	handle, err := registry.StartPipeline(ctx, bgprocess.PipelineSpec{
		SessionID: f.root.ID, ProjectID: f.root.ProjectID, Mode: bgprocess.JobModeBackground,
		Runner: hostcmd.NewRunner(), Request: hostcmd.Request{
			Launch: exec.HostLaunch("scratch reclaim fixture"), ProjectDir: moved,
			Stages: []exec.Stage{{Name: "sleep", Args: []string{"60"}}},
		},
	})
	testutil.FailErr(t, "start background scratch job", err)
	if !registry.HasRunning(f.root.ID) {
		t.Fatal("the real background job was not running")
	}

	testutil.FailErr(t, "reclaim with a background job", f.mgr.Runner.Execution.ReclaimScratch(ctx))
	if _, err := os.Stat(filepath.Join(moved, "note")); err != nil {
		t.Fatalf("live background scratch was reclaimed: %v", err)
	}
	if _, err := os.Stat(orphan.Scratch); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphan scratch survived: %v", err)
	}
	_, err = f.mgr.Processes.StopBackgroundProcess(f.root.ID, handle)
	testutil.FailErr(t, "stop background job", err)
	done, err := registry.Lifecycle.Await(ctx, f.root.ID, handle, 5*time.Second)
	testutil.FailErr(t, "wait for job settlement", err)
	if !done {
		t.Fatal("the background job did not settle")
	}
	testutil.FailErr(t, "reclaim settled background scratch", f.mgr.Runner.Execution.ReclaimScratch(ctx))
	if _, err := os.Stat(moved); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("idle chat scratch survived: %v", err)
	}
	if _, err := os.Stat(worker); err != nil {
		t.Fatalf("unrelated worker turn lost scratch: %v", err)
	}
}

func TestFailedScratchMigrationProtectsLegacyAndDestination(t *testing.T) {
	f := newScratchFixture(t)
	ctx := t.Context()
	legacy, err := f.folders.Ensure(f.root.ID)
	testutil.FailErr(t, "prepare legacy scratch", err)
	moved := f.dir(f.root.ID)
	destination := enginepaths.SessionOutputUnder(f.state, filepath.Base(moved))
	testutil.FailErr(t, "plant occupied destination", os.WriteFile(destination, []byte("occupant"), 0600))
	if err := f.folders.MigrateLegacy(ctx); !errors.Is(err, scratch.ErrMigrationPending) {
		t.Fatalf("occupied migration destination = %v", err)
	}
	if _, err := f.mgr.Runner.Execution.SessionDirectories(ctx, f.root); !errors.Is(err, scratch.ErrMigrationPending) {
		t.Fatalf("affected chat can launch: %v", err)
	}
	if err := f.mgr.Chats.Delete(ctx, f.root.ID); !errors.Is(err, scratch.ErrMigrationPending) {
		t.Fatalf("affected chat deletion = %v", err)
	}
	testutil.FailErr(t, "reclaim around failed migration", f.mgr.Runner.Execution.ReclaimScratch(ctx))
	for _, path := range []string{legacy.Scratch, legacy.Output, destination} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("failed migration lost %q: %v", path, err)
		}
	}
}
