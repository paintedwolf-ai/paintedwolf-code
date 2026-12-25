//go:build unix

package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	osexec "os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/claim"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// startWriter starts a command as the engine does, in a session of its own. Its
// shell leaves a program that keeps writing into dir, then runs rest.
func startWriter(t *testing.T, dir, rest string) (*osexec.Cmd, osprocess.Incarnation) {
	t.Helper()
	reported := filepath.Join(t.TempDir(), "writer.pid")
	cmd := osexec.Command("/bin/sh", "-c", `(trap '' TERM HUP; while :; do echo more >> "$WRITTEN"; sleep 0.02; done) 2>/dev/null &
echo $! > "$REPORTED.tmp" && mv "$REPORTED.tmp" "$REPORTED"; `+rest)
	cmd.Env = append(os.Environ(), "WRITTEN="+filepath.Join(dir, "written"), "REPORTED="+reported)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	testutil.FailErr(t, "start command", cmd.Start())
	var pid int
	testutil.WaitFor(t, "the program reports", func() bool {
		raw, err := os.ReadFile(reported)
		if err == nil {
			pid, err = strconv.Atoi(strings.TrimSpace(string(raw)))
		}
		return err == nil
	})
	writer, ok := osprocess.IncarnationOf(pid)
	if !ok {
		t.Fatal("the program ended at once")
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	return cmd, writer
}

// A worker's folder goes only when every program started there has ended, not only
// the command that started it, whatever kind of folder it is. Until then releasing
// it fails, and releasing it again finds the program. The mounted view has no
// kernel mount here; the processes and their settlement are real.
func TestAWorkersFolderOutlivesEveryProgramStartedThere(t *testing.T) {
	for kind, selector := range map[string]func() *adapter.Selector{
		"mounted": fixtureMountedSelector, "materialized": func() *adapter.Selector { return nil },
	} {
		for name, tc := range map[string]struct {
			rest string
			// ended says that the command itself has ended before the release.
			ended bool
		}{
			"the command runs":                   {rest: "wait"},
			"the command ended, its program not": {rest: "exit 0", ended: true},
		} {
			for _, another := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/another command was started %t", kind, name, another), func(t *testing.T) {
					fixture := newLayeredWorkerFixture(t, selector())
					task := fixture.claim(t)
					record := workspace.BranchProcessRecorder(task.WorkspaceRoot)
					cmd, writer := startWriter(t, task.WorkspaceRoot, tc.rest)
					testutil.FailErr(t, "record command", record(startedAs(t, cmd)))
					waited := make(chan struct{})
					go func() { _ = cmd.Wait(); close(waited) }()
					if tc.ended {
						testutil.AwaitClosed(t, "the command ends", waited)
					}
					if another {
						next := osexec.Command("/bin/sh", "-c", "exit 0")
						testutil.FailErr(t, "start another command", next.Start())
						testutil.FailErr(t, "record another command", record(startedAs(t, next)))
						testutil.FailErr(t, "wait for another command", next.Wait())
					}
					destroy := func() error {
						return fixture.manager.DestroyWorkerWorkspace(t.Context(), &workspace.Binding{Root: task.WorkspaceRoot})
					}
					err := destroy()
					if err == nil && writer.Phase().MayRun() {
						t.Fatal("the folder was released while a program started there still runs")
					}
					if err != nil {
						if _, statErr := os.Stat(task.WorkspaceRoot); statErr != nil {
							t.Fatalf("the release failed with %v and the folder went: %v", err, statErr)
						}
						testutil.FailErr(t, "end the program", syscall.Kill(writer.PID, syscall.SIGKILL))
						testutil.WaitFor(t, "the program ends", func() bool { return !writer.Phase().MayRun() })
						testutil.FailErr(t, "release again", destroy())
					}
					if _, statErr := os.Stat(task.WorkspaceRoot); !os.IsNotExist(statErr) {
						t.Fatalf("the released folder is still there: %v", statErr)
					}
				})
			}
		}
	}
}

func folderHolds(t *testing.T, dir, content string) bool {
	t.Helper()
	found := false
	testutil.FailErr(t, "search the folder", filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		raw, err := os.ReadFile(path)
		found = found || string(raw) == content
		return err
	}))
	return found
}

// After an engine was killed its companion may have failed too. The next engine
// knows only what is on disk, and ends the programs left in every folder when it
// starts, whatever fails for a folder before. A worker whose folder may still be
// written into is held, and so is one whose view cannot be recovered, but nobody else
// is. Each folder and what it holds stay, changes too that no result has yet.
func TestTheNextEngineEndsProgramsLeftInEveryWorkersFolder(t *testing.T) {
	const unsaved = "package unsaved\n"
	overwrite := func(t *testing.T, path string) {
		t.Helper()
		testutil.FailErr(t, "make room for the file", os.MkdirAll(filepath.Dir(path), 0o700))
		testutil.FailErr(t, "damage the file", os.WriteFile(path, []byte("{"), 0o600))
	}
	for kind, selector := range map[string]func() *adapter.Selector{
		"mounted": fixtureMountedSelector, "copied": func() *adapter.Selector { return nil },
	} {
		for name, first := range map[string]struct {
			damage func(t *testing.T, fixture *layeredWorkerFixture, task *api.WorkerTask)
			// unknown says that nothing names the programs of the folder any more.
			unknown bool
			// held says that the worker is held although its programs have ended.
			held bool
			only string // the one kind of folder that this can happen to
		}{
			"nothing fails": {damage: func(*testing.T, *layeredWorkerFixture, *api.WorkerTask) {}},
			"the record of its programs cannot be read": {unknown: true, damage: func(t *testing.T, fixture *layeredWorkerFixture, task *api.WorkerTask) {
				overwrite(t, programsRecord(t, fixture, kind, task))
			}},
			"its view cannot be recovered": {held: true, only: "mounted", damage: func(t *testing.T, fixture *layeredWorkerFixture, task *api.WorkerTask) {
				writeThroughClaimedView(t, fixture.views, task, "main.go", unsaved)
				overwrite(t, filepath.Join(openFixtureRecovery(t, fixture.branches).RootDir(), "journals", filepath.Base(task.WorkspaceRoot)+".json"))
			}},
			"its result cannot be read": {damage: func(t *testing.T, _ *layeredWorkerFixture, task *api.WorkerTask) {
				meta := enginepaths.MetaDirForBranchRoot(task.WorkspaceRoot)
				job, err := workspace.LoadJobMeta(meta)
				testutil.FailErr(t, "read the worker's record", err)
				job.CheckpointStoreDir, job.LastPublishedCheckpointID = t.TempDir(), "damaged"
				overwrite(t, filepath.Join(job.CheckpointStoreDir, "checkpoints", job.LastPublishedCheckpointID, "manifest.json"))
				testutil.FailErr(t, "name the damaged result", workspace.WriteJobMeta(meta, job))
			}},
		} {
			if first.only != "" && first.only != kind {
				continue
			}
			for _, round := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/in a round %t", kind, name, round), func(t *testing.T) {
					fixture := newLayeredWorkerFixture(t, selector())
					fixture.manager.WithRecovery(openFixtureRecovery(t, fixture.branches))
					fixture.queue.maxRunning = 2
					tasks := []*api.WorkerTask{fixture.claimIn(t, round), fixture.claimIn(t, round)}
					slices.SortFunc(tasks, func(a, b *api.WorkerTask) int { return strings.Compare(a.ID, b.ID) })
					writers := map[string]osprocess.Incarnation{}
					for _, task := range tasks {
						cmd, writer := startWriter(t, task.WorkspaceRoot, "wait")
						testutil.FailErr(t, "record command", workspace.BranchProcessRecorder(task.WorkspaceRoot)(startedAs(t, cmd)))
						go func() { _ = cmd.Wait() }()
						writers[task.ID] = writer
					}
					first.damage(t, fixture, tasks[0])

					// Whatever fails for the first folder is returned; it is the workers that count here.
					err := SettleWorkerViewsAtStartup(t.Context(), fixture.queue, fixture.queue.Branches, fixture.manager)
					for i, task := range tasks {
						unknown := first.unknown && i == 0
						if left := writers[task.ID].Phase().MayRun(); left != unknown {
							t.Errorf("a program still writes into folder %d: %t (start: %v)", i, left, err)
						}
						_, held := workspace.BranchHeld(task.WorkspaceRoot)
						if want := unknown || first.held && i == 0; held != want {
							t.Errorf("worker %d is held: %t, want %t (start: %v)", i, held, want, err)
						}
						if first.held && i == 0 && !folderHolds(t, enginepaths.MetaDirForBranchRoot(task.WorkspaceRoot), unsaved) {
							t.Error("the changes that no result has yet are gone")
						}
						if kind == "copied" {
							if _, err := os.Stat(filepath.Join(task.WorkspaceRoot, "written")); err != nil {
								t.Errorf("folder %d lost what was written: %v", i, err)
							}
						}
					}
				})
			}
		}
	}
}

// programsRecord names the file that says which programs were started in a folder.
func programsRecord(t *testing.T, fixture *layeredWorkerFixture, kind string, task *api.WorkerTask) string {
	t.Helper()
	record := filepath.Join(enginepaths.MetaDirForBranchRoot(task.WorkspaceRoot), "writers.json")
	if kind == "mounted" {
		name := filepath.Base(task.WorkspaceRoot)
		record = filepath.Join(openFixtureRecovery(t, fixture.branches).RootDir(), "mounts", name+"__"+name+".json")
	}
	if _, err := os.Stat(record); err != nil {
		t.Fatalf("the programs of the folder are not recorded there: %v", err)
	}
	return record
}

// Whoever asks about a folder gets the answer for that folder, whether or not it is
// named after the job that runs there: which programs are left, and its private Git.
func TestAFolderIsKnownByItsOwnName(t *testing.T) {
	for kind, selector := range map[string]func() *adapter.Selector{
		"mounted": fixtureMountedSelector, "copied": func() *adapter.Selector { return nil },
	} {
		for _, round := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/in a round %t", kind, round), func(t *testing.T) {
				fixture := newLayeredWorkerFixture(t, selector())
				fixture.manager.WithRecovery(openFixtureRecovery(t, fixture.branches))
				task := fixture.claimIn(t, round)
				if _, finish, managed, err := privategit.PrepareViewGitOperation(t.Context(), task.WorkspaceRoot, enginepaths.BranchNameOf(task.WorkspaceRoot)); err != nil || !managed {
					t.Errorf("a Git command in the folder: managed %t, error %v", managed, err)
				} else if err := finish(); err != nil {
					t.Errorf("finish the Git command: %v", err)
				}
				if fixture.manager.ProgramsLeft(task.WorkspaceRoot) {
					t.Error("a program is left before one was started")
				}
				cmd, writer := startWriter(t, task.WorkspaceRoot, "exit 0")
				testutil.FailErr(t, "record command", workspace.BranchProcessRecorder(task.WorkspaceRoot)(startedAs(t, cmd)))
				_ = cmd.Wait()
				if !fixture.manager.ProgramsLeft(task.WorkspaceRoot) {
					t.Error("no program is left while one writes into the folder")
				}
				testutil.FailErr(t, "end the program", syscall.Kill(writer.PID, syscall.SIGKILL))
				// What the writer started itself ends a moment later.
				testutil.WaitFor(t, "no program is left", func() bool { return !fixture.manager.ProgramsLeft(task.WorkspaceRoot) })
			})
		}
	}
}

// folderExecutor notes the jobs it was given, in their order.
type folderExecutor struct {
	mu   sync.Mutex
	jobs []string
}

func (e *folderExecutor) Execute(_ context.Context, task api.WorkerTask, _ WorkerRunContext) (api.WorkerResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.jobs = append(e.jobs, task.ID)
	return api.WorkerResult{Status: "complete"}, nil
}

func (*folderExecutor) AbortWorkerRuntime(context.Context, api.WorkerTask) error { return nil }

func (e *folderExecutor) ran(job string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Contains(e.jobs, job)
}

// heldFolder is a worker's folder that the next engine holds: a program of the
// interrupted job still writes there, and the record that names it is damaged.
type heldFolder struct {
	fixture *layeredWorkerFixture
	job     *api.WorkerTask
	writer  osprocess.Incarnation
	// waiting is the job that waits for the folder.
	waiting string
	record  string
	raw     []byte
}

func holdFolder(t *testing.T, kind, waiting string) *heldFolder {
	t.Helper()
	selector := func() *adapter.Selector { return nil }
	if kind == "mounted" {
		selector = fixtureMountedSelector
	}
	h := &heldFolder{fixture: newLayeredWorkerFixture(t, selector())}
	h.fixture.manager.WithRecovery(openFixtureRecovery(t, h.fixture.branches))
	var worker *roundWorker
	if waiting == "the interrupted job without a round" {
		h.job = h.fixture.claim(t)
	} else {
		worker = h.fixture.newRoundWorker(t)
		h.job = h.fixture.claimEnqueued(t, worker.enqueue(t))
	}
	cmd, writer := startWriter(t, h.job.WorkspaceRoot, "exit 0")
	h.writer = writer
	testutil.FailErr(t, "record command", workspace.BranchProcessRecorder(h.job.WorkspaceRoot)(startedAs(t, cmd)))
	_ = cmd.Wait()
	h.record = programsRecord(t, h.fixture, kind, h.job)
	raw, err := os.ReadFile(h.record)
	testutil.FailErr(t, "read the record", err)
	h.raw = raw
	testutil.FailErr(t, "damage the record", os.WriteFile(h.record, []byte("{"), 0o600))
	testutil.FailErr(t, "start the next engine", SettleWorkerViewsAtStartup(t.Context(), h.fixture.queue, h.fixture.queue.Branches, h.fixture.manager))
	h.waiting = h.job.ID
	if waiting == "the next round" {
		if won, err := h.fixture.queue.Fail(t.Context(), h.job, os.ErrDeadlineExceeded); err != nil || !won {
			t.Fatalf("end the round: won=%t err=%v", won, err)
		}
		h.waiting = worker.enqueue(t)
	} else {
		_, err := h.fixture.db.ExecContext(t.Context(), `UPDATE worker_jobs SET lease_expires_at = ? WHERE id = ?`, timelayout.Format(time.Now().Add(-time.Minute)), h.job.ID)
		testutil.FailErr(t, "let the claim of the ended engine expire", err)
	}
	return h
}

func (h *heldFolder) endWriter(t *testing.T) {
	t.Helper()
	testutil.FailErr(t, "end the program", syscall.Kill(h.writer.PID, syscall.SIGKILL))
	testutil.WaitFor(t, "the program ends", func() bool { return !h.writer.Phase().MayRun() })
}

// poll runs the queue's poller until the test ends.
func (h *heldFolder) poll(t *testing.T) *folderExecutor {
	t.Helper()
	executor := &folderExecutor{}
	config := DefaultWorkersConfig()
	config.Poller.MaintenanceIntervalMs = 20
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = NewLocalWorkerPoller(h.fixture.queue, executor, config, discardOutcomeRecorder{}).Run(ctx)
	}()
	t.Cleanup(func() { stop(); <-done })
	return executor
}

// A job whose folder a program of an earlier engine may still write into is not
// given out, whichever job it is. It stays pending beside the jobs of others, and the
// same engine runs it once the programs are known to have ended.
func TestAJobWaitsWhileItsFolderIsHeld(t *testing.T) {
	for _, kind := range []string{"mounted", "copied"} {
		for _, waiting := range []string{"the interrupted round", "the next round", "the interrupted job without a round"} {
			t.Run(kind+"/"+waiting, func(t *testing.T) {
				h := holdFolder(t, kind, waiting)
				queue := h.fixture.queue
				executor := h.poll(t)
				testutil.WaitFor(t, "the job is pending or ran", func() bool {
					job, ok := queue.Get(h.waiting)
					return ok && job.Status == api.WorkerStatusPending || executor.ran(h.waiting)
				})
				// Jobs are given out by their age, so a later one that ran shows that the older was passed over.
				other := h.fixture.enqueue(t, "")
				testutil.WaitFor(t, "a job of another worker runs", func() bool { return executor.ran(other) })
				if job, ok := queue.Get(h.waiting); !ok || job.Status != api.WorkerStatusPending || executor.ran(h.waiting) {
					t.Fatalf("the job is %q and ran %t while a program may write into its folder", job.Status, executor.ran(h.waiting))
				}
				if !h.writer.Phase().MayRun() {
					t.Error("the program ended, so the wait shows nothing")
				}
				if state, _, ok := workspace.BranchWorkspaceState(h.job.WorkspaceRoot); !ok || state.Readiness != claim.StateRecoveryRequired {
					t.Errorf("the held folder reads as %q", state.Readiness)
				}
				h.endWriter(t)
				testutil.FailErr(t, "mend the record", os.WriteFile(h.record, h.raw, 0o600))
				testutil.WaitFor(t, "the job runs", func() bool { return executor.ran(h.waiting) })
				if _, held := workspace.BranchHeld(h.job.WorkspaceRoot); held {
					t.Error("the job ran in a folder that is still held")
				}
			})
		}
	}
}

// A record that cannot be read holds a folder no longer than its programs can live,
// which is until the computer restarts. The worker says so, and it can be closed
// before that: its files are saved and the folder stays.
func TestAnUnreadableRecordHoldsAFolderForItsBoot(t *testing.T) {
	for _, kind := range []string{"mounted", "copied"} {
		t.Run(kind, func(t *testing.T) {
			h := holdFolder(t, kind, "the interrupted round")
			root := h.job.WorkspaceRoot
			h.endWriter(t)
			if hold, held := workspace.BranchHeld(root); !held || !hold.RecordUnreadable {
				t.Errorf("the folder is held %t for %+v, want an unreadable record", held, hold)
			}
			if kind == "copied" {
				testutil.FailErr(t, "change a file", os.WriteFile(filepath.Join(root, "main.go"), []byte("package unsaved\n"), 0o600))
			}
			testutil.FailErr(t, "close the worker", h.fixture.queue.Cancel(t.Context(), h.job.ID, nil))
			if job, ok := h.fixture.queue.Get(h.job.ID); !ok || job.Status != api.WorkerStatusCanceled {
				t.Errorf("the worker's job is %q after it was closed", job.Status)
			}
			if _, err := os.Stat(root); err != nil {
				t.Errorf("the folder went while nobody knows who uses it: %v", err)
			}
			if kind == "copied" {
				saved, err := openFixtureRecovery(t, h.fixture.branches).ListInterruptedRecords(filepath.Base(root))
				if err != nil || len(saved) == 0 {
					t.Errorf("the changed files were not saved: %v, %v", saved, err)
				}
			}
			free := func() bool {
				_, _ = workspace.RecoverHeldBranches(t.Context())
				_, held := workspace.BranchHeld(root)
				return !held
			}
			if free() {
				t.Error("the folder is free although the record may name a program of this boot")
			}
			marks, err := filepath.Glob(h.record + ".boot-*")
			testutil.FailErr(t, "find the record's boot", err)
			if len(marks) != 1 {
				t.Fatalf("the record names the boots %v, want one", marks)
			}
			testutil.FailErr(t, "restart the computer", os.Rename(marks[0], h.record+".boot-before"))
			if !free() {
				t.Error("the folder is still held after a restart of the computer")
			}
		})
	}
}

// Whoever ends a worker's jobs learns when a program of theirs may be left, and
// the worker's folder stays exactly as long as that program does.
func TestEveryStopOfAWorkersJobsSaysWhatItLeft(t *testing.T) {
	const session, project = "worker-session", "worker-project"
	for name, stop := range map[string]func(*bgprocess.ProcessLifecycle, string, string) error{
		"the worker's session goes": func(jobs *bgprocess.ProcessLifecycle, _, _ string) error {
			return jobs.DisposeSession(t.Context(), session, bgprocess.TerminationWorkerCompleted)
		},
		"its turn ends": func(jobs *bgprocess.ProcessLifecycle, _, _ string) error {
			return jobs.StopTurnProcesses(t.Context(), session, bgprocess.TerminationStoppedByUser)
		},
		"a folder leaves the project": func(jobs *bgprocess.ProcessLifecycle, folder, _ string) error {
			return jobs.StopUnderRoot(t.Context(), project, nil, folder, nil, bgprocess.TerminationRootDetached)
		},
		"a job is named with the folder": func(jobs *bgprocess.ProcessLifecycle, folder, handle string) error {
			return jobs.StopUnderRoot(t.Context(), "", nil, folder,
				[]bgprocess.RootProcess{{Handle: handle, SessionID: session, Cwd: folder}}, bgprocess.TerminationRootDetached)
		},
	} {
		for _, complete := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/its jobs ended completely %t", name, complete), func(t *testing.T) {
				fixture := newLayeredWorkerFixture(t, nil)
				task := fixture.claim(t)
				cmd, writer := startWriter(t, task.WorkspaceRoot, "exit 0")
				testutil.FailErr(t, "record command", workspace.BranchProcessRecorder(task.WorkspaceRoot)(startedAs(t, cmd)))
				_ = cmd.Wait()

				registry := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
				defer func() { _ = registry.Lifecycle.Close(context.WithoutCancel(t.Context())) }()
				handle, err := registry.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
					SessionID: session, ProjectID: project, CommandLine: "writer", Cwd: task.WorkspaceRoot, Continued: true,
					Run: func(ctx context.Context, _, _ io.Writer) (bgprocess.ProgramJobResult, error) {
						<-ctx.Done()
						if !complete {
							return bgprocess.ProgramJobResult{ExitCode: -1}, fmt.Errorf("stop the writer: %w", exec.ErrStopIncomplete)
						}
						if err := syscall.Kill(writer.PID, syscall.SIGKILL); err != nil {
							return bgprocess.ProgramJobResult{ExitCode: -1}, err
						}
						return bgprocess.ProgramJobResult{ExitCode: 130}, ctx.Err()
					},
				})
				testutil.FailErr(t, "start job", err)

				err = stop(registry.Lifecycle, task.WorkspaceRoot, handle)
				if errors.Is(err, exec.ErrStopIncomplete) == complete || complete && err != nil {
					t.Fatalf("the stop returned %v, want it complete: %t", err, complete)
				}
				release := func() error {
					return fixture.manager.DestroyWorkerWorkspace(t.Context(), &workspace.Binding{Root: task.WorkspaceRoot})
				}
				if !complete {
					err := release()
					if _, statErr := os.Stat(task.WorkspaceRoot); err == nil || statErr != nil {
						t.Fatalf("the release returned %v and looking for the folder %v while the program runs", err, statErr)
					}
					testutil.FailErr(t, "end the program", syscall.Kill(writer.PID, syscall.SIGKILL))
				}
				testutil.WaitFor(t, "the program ends", func() bool { return !writer.Phase().MayRun() })
				testutil.FailErr(t, "release the folder", release())
				if _, err := os.Stat(task.WorkspaceRoot); !os.IsNotExist(err) {
					t.Fatalf("the released folder is still there: %v", err)
				}
			})
		}
	}
}

// A round that ends with a program still writing into its folder holds that folder
// in the same running engine: the next round waits until the program ends, and
// maintenance frees the folder so the next round starts.
func TestARoundWithProgramsLeftHoldsItsFolderUntilTheyEnd(t *testing.T) {
	for _, kind := range []string{"mounted", "copied"} {
		t.Run(kind, func(t *testing.T) {
			selector := func() *adapter.Selector { return nil }
			if kind == "mounted" {
				selector = fixtureMountedSelector
			}
			fixture := newLayeredWorkerFixture(t, selector())
			fixture.manager.WithRecovery(openFixtureRecovery(t, fixture.branches))
			worker := fixture.newRoundWorker(t)
			round1 := fixture.claimEnqueued(t, worker.enqueue(t))
			cmd, writer := startWriter(t, round1.WorkspaceRoot, "exit 0")
			testutil.FailErr(t, "record command", workspace.BranchProcessRecorder(round1.WorkspaceRoot)(startedAs(t, cmd)))
			_ = cmd.Wait()
			if won, err := fixture.queue.Fail(t.Context(), round1, os.ErrDeadlineExceeded); err != nil || !won {
				t.Fatalf("end round 1: won=%t err=%v", won, err)
			}
			fixture.manager.HoldBranch(round1.WorkspaceRoot)
			if hold, held := workspace.BranchHeld(round1.WorkspaceRoot); !held || hold.Commands != 1 {
				t.Fatalf("folder held = %t (%+v), want held with 1 command", held, hold)
			}
			if state, _, ok := workspace.BranchWorkspaceState(round1.WorkspaceRoot); !ok || state.Readiness != claim.StateRecoveryRequired {
				t.Fatalf("held folder reads as %q, want %q", state.Readiness, claim.StateRecoveryRequired)
			}
			round2 := worker.enqueue(t)
			h := &heldFolder{fixture: fixture, job: round1, writer: writer, waiting: round2}
			executor := h.poll(t)
			other := fixture.enqueue(t, "")
			testutil.WaitFor(t, "a job of another worker runs", func() bool { return executor.ran(other) })
			if job, ok := fixture.queue.Get(round2); !ok || job.Status != api.WorkerStatusPending || executor.ran(round2) {
				t.Fatalf("round 2 is %q and ran %t while a program still writes into its folder", job.Status, executor.ran(round2))
			}
			h.endWriter(t)
			testutil.WaitFor(t, "round 2 runs once the program ends", func() bool { return executor.ran(round2) })
			if _, held := workspace.BranchHeld(round1.WorkspaceRoot); held {
				t.Error("round 2 ran in a folder that is still held")
			}
		})
	}
}

// When a record of writers was unreadable at engine start, nobody stopped its
// programs. Once the record can be read again, maintenance carries out the stop
// itself and frees the folder without waiting for the program to exit on its own.
func TestAnUnreadableRecordEndsItsProgramsOnceReadable(t *testing.T) {
	for _, kind := range []string{"mounted", "copied"} {
		t.Run(kind, func(t *testing.T) {
			selector := func() *adapter.Selector { return nil }
			if kind == "mounted" {
				selector = fixtureMountedSelector
			}
			fixture := newLayeredWorkerFixture(t, selector())
			fixture.manager.WithRecovery(openFixtureRecovery(t, fixture.branches))
			worker := fixture.newRoundWorker(t)
			job := fixture.claimEnqueued(t, worker.enqueue(t))
			cmd, writer := startWriter(t, job.WorkspaceRoot, "wait")
			testutil.FailErr(t, "record command", workspace.BranchProcessRecorder(job.WorkspaceRoot)(startedAs(t, cmd)))
			go func() { _ = cmd.Wait() }()
			record := programsRecord(t, fixture, kind, job)
			raw, err := os.ReadFile(record)
			testutil.FailErr(t, "read the record", err)
			testutil.FailErr(t, "damage the record", os.WriteFile(record, []byte("{"), 0o600))
			testutil.FailErr(t, "start the next engine", SettleWorkerViewsAtStartup(t.Context(), fixture.queue, fixture.queue.Branches, fixture.manager))
			if won, err := fixture.queue.Fail(t.Context(), job, os.ErrDeadlineExceeded); err != nil || !won {
				t.Fatalf("end the round: won=%t err=%v", won, err)
			}
			waiting := worker.enqueue(t)
			if hold, held := workspace.BranchHeld(job.WorkspaceRoot); !held || !hold.RecordUnreadable {
				t.Fatalf("folder held = %t (%+v), want unreadable record", held, hold)
			}
			h := &heldFolder{fixture: fixture, job: job, writer: writer, waiting: waiting, record: record, raw: raw}
			executor := h.poll(t)
			other := fixture.enqueue(t, "")
			testutil.WaitFor(t, "a job of another worker runs", func() bool { return executor.ran(other) })
			if executor.ran(waiting) || !writer.Phase().MayRun() {
				t.Fatalf("waiting job ran %t, writer running %t before record became readable", executor.ran(waiting), writer.Phase().MayRun())
			}
			testutil.FailErr(t, "mend the record", os.WriteFile(record, raw, 0o600))
			testutil.WaitFor(t, "maintenance ends the program and starts the waiting round", func() bool { return executor.ran(waiting) })
			if writer.Phase().MayRun() {
				t.Error("the writer is still running after maintenance freed the folder")
			}
			if _, held := workspace.BranchHeld(job.WorkspaceRoot); held {
				t.Error("the folder is still held after maintenance stopped its writer")
			}
		})
	}
}
