//go:build darwin || linux

package session

import (
	"context"
	"errors"
	"fmt"
	"io"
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
	"github.com/lycaon/lycaon/internal/session/store"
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

// Whoever deletes a chat or a project gets that at the first try. A program that
// could not be ended keeps only the scratch folder of its own session. Clearing the
// scratch of all chats by hand keeps that folder too, and says so.
func TestADeletedChatLeavesOnlyTheScratchThatAProgramMayUse(t *testing.T) {
	for name, remove := range map[string]func(*testing.T, scratchFixture){
		"nothing": nil,
		"chat": func(t *testing.T, f scratchFixture) {
			testutil.FailErr(t, "delete the chat", f.mgr.Chats.Delete(t.Context(), f.root.ID))
		},
		"project": func(t *testing.T, f scratchFixture) {
			testutil.FailErr(t, "stop the project", f.mgr.ProjectControl.StopProjectBackground(t.Context(), f.root.ProjectID))
			testutil.FailErr(t, "delete its chats", f.mgr.Chats.RetireForProjectDelete(t.Context(), f.root.ProjectID, nil))
		},
	} {
		for _, complete := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/its programs ended %t", name, complete), func(t *testing.T) {
				f := newScratchFixture(t)
				used, other := f.toolContext(t, f.root).Host.SessionScratchDir, f.toolContext(t, f.worker).Host.SessionScratchDir
				registry := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
				t.Cleanup(func() { _ = registry.Lifecycle.Close(context.WithoutCancel(t.Context())) })
				f.mgr.SetBackgroundRegistry(registry)
				_, err := registry.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
					SessionID: f.root.ID, ProjectID: f.root.ProjectID, CommandLine: "job", Cwd: used, Continued: true,
					Run: func(ctx context.Context, _, _ io.Writer) (bgprocess.ProgramJobResult, error) {
						<-ctx.Done()
						if complete {
							return bgprocess.ProgramJobResult{ExitCode: 130}, ctx.Err()
						}
						return bgprocess.ProgramJobResult{ExitCode: -1}, fmt.Errorf("stop the job: %w", exec.ErrStopIncomplete)
					},
				})
				testutil.FailErr(t, "start a job", err)

				if remove == nil {
					if err := registry.Lifecycle.StopTurnProcesses(t.Context(), f.root.ID, bgprocess.TerminationStoppedByUser); errors.Is(err, exec.ErrStopIncomplete) == complete {
						t.Errorf("stopping the chat's job returned %v", err)
					}
				} else {
					remove(t, f)
					if _, err := f.store.Sessions.Get(t.Context(), f.root.ID); !errors.Is(err, store.ErrSessionNotFound) {
						t.Errorf("the deleted chat reads as %v", err)
					}
				}
				if err := f.mgr.Runner.Execution.ReclaimScratch(t.Context()); errors.Is(err, scratch.ErrProgramsLeft) == complete || complete && err != nil {
					t.Errorf("clearing the scratch of all chats returned %v", err)
				}
				if _, err := os.Stat(used); errors.Is(err, os.ErrNotExist) != complete {
					t.Errorf("its scratch folder reads as %v", err)
				}
				// A living chat and its workers keep their folders together.
				if _, err := os.Stat(other); errors.Is(err, os.ErrNotExist) == (remove == nil && !complete) {
					t.Errorf("the scratch folder of its worker reads as %v", err)
				}
			})
		}
	}
}
