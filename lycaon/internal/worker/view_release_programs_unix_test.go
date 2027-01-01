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
	"syscall"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerrecords"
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

// programsWriteTo names where a program of the worker writes. The mounted view has no
// kernel mount here, so what it writes does not appear at the mount point.
func programsWriteTo(t *testing.T, kind string, task *api.WorkerTask) string {
	t.Helper()
	if kind == "mounted" {
		return t.TempDir()
	}
	return task.WorkspaceRoot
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
					cmd, writer := startWriter(t, programsWriteTo(t, kind, task), tc.rest)
					testutil.FailErr(t, "record command", record(incarnationOf(t, cmd)))
					waited := make(chan struct{})
					go func() { _ = cmd.Wait(); close(waited) }()
					if tc.ended {
						testutil.AwaitClosed(t, "the command ends", waited)
					}
					if another {
						next := osexec.Command("/bin/sh", "-c", "exit 0")
						testutil.FailErr(t, "start another command", next.Start())
						testutil.FailErr(t, "record another command", record(incarnationOf(t, next)))
						testutil.FailErr(t, "wait for another command", next.Wait())
					}
					destroy := func() error {
						return fixture.manager.DestroyWorkerWorkspace(t.Context(), &workspace.Binding{Root: task.WorkspaceRoot, RetainedInRecovery: true})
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

// roundWorker is a named worker. Its folder outlives each of its jobs.
type roundWorker struct {
	fixture *layeredWorkerFixture
	records *workerrecords.Store
	parent  workerrecords.Actor
	id      string
	child   string
}

func (f *layeredWorkerFixture) newRoundWorker(t *testing.T) roundWorker {
	t.Helper()
	sessions := store.NewSQL(f.db).Sessions
	parent, err := sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)
	child, err := sessions.CreateChild(t.Context(), parent, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create child", err)
	w := roundWorker{
		fixture: f, records: workerrecords.New(f.db), child: child.ID,
		parent: workerrecords.Actor{SessionID: parent.ID, Role: workerrecords.RoleCoordinator, PrincipalID: parent.ID},
	}
	created, err := w.records.CreateWorker(t.Context(), w.parent, workerrecords.Op{ID: "create-" + child.ID}, workerrecords.WorkerSpec{
		Name: "fixer", AgentType: "implementer", ScopeMode: "write", ChildSessionID: child.ID,
	})
	testutil.FailErr(t, "create worker", err)
	w.id = created.WorkerID
	f.queue.Branches.SetWorkerLanes(&WorkerLanes{Lanes: workerlane.New(f.manager, w.records), Records: w.records, Checkpoints: f.recovery, State: workerlane.NewM14State(f.queue.reads)})
	return w
}

func (w roundWorker) enqueue(t *testing.T) string {
	t.Helper()
	job := uuid.NewString()
	testutil.FailErr(t, "insert job", w.fixture.queue.store.InsertTask(t.Context(), api.WorkerTask{
		ID: job, ProjectID: testdbseed.DefaultProjectID, WorkspacePath: w.fixture.source, WorkspaceRootID: "root-id",
		ParentSessionID: w.parent.SessionID, ChildSessionID: w.child, Status: api.WorkerStatusPending, ExecutionTarget: api.ExecutionTargetLocal,
		Scope:     &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"main.go"}},
		AgentType: "implementer", Prompt: "Update main.go", Brief: "Update main.go",
	}))
	_, err := w.records.AdmitRound(t.Context(), w.parent, workerrecords.Op{ID: "admit-" + job}, w.id, workerrecords.RoundSpec{JobID: job, ExecutionTarget: "local"})
	testutil.FailErr(t, "admit round", err)
	return job
}

func (f *layeredWorkerFixture) claimEnqueued(t *testing.T, job string) *api.WorkerTask {
	t.Helper()
	next, err := f.queue.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim job", err)
	claimed, err := f.queue.Branches.ClaimWorkerBranch(t.Context(), job)
	testutil.FailErr(t, "claim folder", err)
	claimed.ClaimToken = next.ClaimToken
	return claimed
}

// claimIn starts a job in a folder of its own, or a round in its worker's folder.
func (f *layeredWorkerFixture) claimIn(t *testing.T, round bool) *api.WorkerTask {
	t.Helper()
	if !round {
		return f.claim(t)
	}
	return f.claimEnqueued(t, f.newRoundWorker(t).enqueue(t))
}

func (f *layeredWorkerFixture) recoveryDir() string {
	return filepath.Join(enginepaths.WorkerRecoveryRootUnder(filepath.Dir(f.branches)), "state")
}

func (f *layeredWorkerFixture) stopRequested(t *testing.T, job string) bool {
	t.Helper()
	var requested bool
	testutil.FailErr(t, "read the stop", f.db.QueryRowContext(t.Context(), `SELECT cancel_requested_at IS NOT NULL FROM worker_jobs WHERE id = ?`, job).Scan(&requested))
	return requested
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
				writeThroughClaimedView(t, fixture.selector, task, "main.go", unsaved)
				overwrite(t, filepath.Join(fixture.recoveryDir(), "journals", filepath.Base(task.WorkspaceRoot)+".json"))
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
					fixture.queue.maxRunning = 2
					tasks := []*api.WorkerTask{fixture.claimIn(t, round), fixture.claimIn(t, round)}
					slices.SortFunc(tasks, func(a, b *api.WorkerTask) int { return strings.Compare(a.ID, b.ID) })
					writers := map[string]osprocess.Incarnation{}
					for _, task := range tasks {
						cmd, writer := startWriter(t, programsWriteTo(t, kind, task), "wait")
						testutil.FailErr(t, "record command", workspace.BranchProcessRecorder(task.WorkspaceRoot)(incarnationOf(t, cmd)))
						go func() { _ = cmd.Wait() }()
						writers[task.ID] = writer
					}
					first.damage(t, fixture, tasks[0])

					// Whatever fails for the first folder is returned; it is the workers that count here.
					err := SettleWorkerViewsAtStartup(t.Context(), fixture.queue, fixture.manager)
					for i, task := range tasks {
						unknown := first.unknown && i == 0
						if left := writers[task.ID].Phase().MayRun(); left != unknown {
							t.Errorf("a program still writes into folder %d: %t (start: %v)", i, left, err)
						}
						// A mounted view without a result is given up, which ends its worker. One that is held does not end.
						current, known := fixture.queue.reads.Get(task.ID)
						held := known && !current.Status.IsTerminal() && fixture.stopRequested(t, task.ID)
						if round {
							_, claimErr := fixture.queue.Branches.ClaimWorkerBranch(t.Context(), task.ID)
							held = claimErr != nil
						}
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
		record = filepath.Join(fixture.recoveryDir(), "mounts", name+"__"+name+".json")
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
				task := fixture.claimIn(t, round)
				if _, finish, managed, err := privategit.PrepareViewGitOperation(t.Context(), task.WorkspaceRoot, string(enginepaths.BranchNameOf(task.WorkspaceRoot))); err != nil || !managed {
					t.Errorf("a Git command in the folder: managed %t, error %v", managed, err)
				} else if err := finish(); err != nil {
					t.Errorf("finish the Git command: %v", err)
				}
				if fixture.manager.ProgramsLeft(task.WorkspaceRoot) {
					t.Error("a program is left before one was started")
				}
				cmd, writer := startWriter(t, task.WorkspaceRoot, "exit 0")
				testutil.FailErr(t, "record command", workspace.BranchProcessRecorder(task.WorkspaceRoot)(incarnationOf(t, cmd)))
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

// A folder that a program of an earlier engine may still write into takes no later
// round of its worker. It is offered again once the programs are known to have
// ended, by the same engine.
func TestAHeldFolderTakesTheNextRoundOnceItsProgramsHaveEnded(t *testing.T) {
	for kind, selector := range map[string]func() *adapter.Selector{
		"mounted": fixtureMountedSelector, "copied": func() *adapter.Selector { return nil },
	} {
		t.Run(kind, func(t *testing.T) {
			fixture := newLayeredWorkerFixture(t, selector())
			worker := fixture.newRoundWorker(t)
			first := fixture.claimEnqueued(t, worker.enqueue(t))
			cmd, writer := startWriter(t, programsWriteTo(t, kind, first), "exit 0")
			testutil.FailErr(t, "record command", workspace.BranchProcessRecorder(first.WorkspaceRoot)(incarnationOf(t, cmd)))
			_ = cmd.Wait()
			record := programsRecord(t, fixture, kind, first)
			raw, err := os.ReadFile(record)
			testutil.FailErr(t, "read the record", err)
			testutil.FailErr(t, "damage the record", os.WriteFile(record, []byte("{"), 0o600))
			testutil.FailErr(t, "start the next engine", SettleWorkerViewsAtStartup(t.Context(), fixture.queue, fixture.manager))

			// The round is stopped. The worker takes no other round before the stop has
			// finished, and that waits for the program.
			if err := fixture.queue.Cancel(t.Context(), first.ID, nil); err == nil {
				t.Error("the stopped round ended while a program may write into its folder")
			}
			if current, known := fixture.queue.reads.Get(first.ID); !known || current.Status.IsTerminal() {
				t.Error("the stopped round counts as ended while a program may write into its folder")
			}
			if !writer.Phase().MayRun() {
				t.Error("the program ended, so the refusal shows nothing")
			}

			testutil.FailErr(t, "end the program", syscall.Kill(writer.PID, syscall.SIGKILL))
			testutil.FailErr(t, "mend the record", os.WriteFile(record, raw, 0o600))
			testutil.WaitFor(t, "no program is left", func() bool { return !fixture.manager.ProgramsLeft(first.WorkspaceRoot) })

			// Reading the worker's state shows that the folder waits, and starts nothing.
			state := workerlane.NewM14State(fixture.queue.reads)
			for range 2 {
				if recovering, err := state.Readiness(t.Context(), first.WorkspaceRoot); err != nil || !recovering {
					t.Errorf("the folder reads as recovering %t with %v before anybody recovered it", recovering, err)
				}
			}
			poller := NewLocalWorkerPoller(fixture.queue, fixture.queue.reads, &countingStartExecutor{}, DefaultWorkersConfig(), discardOutcomeRecorder{})
			testutil.FailErr(t, "one round of maintenance", poller.maintain(t.Context()))
			if recovering, err := state.Readiness(t.Context(), first.WorkspaceRoot); err != nil || recovering {
				t.Errorf("the folder reads as recovering %t with %v after its recovery", recovering, err)
			}
			testutil.FailErr(t, "finish the stop", fixture.queue.Cancel(t.Context(), first.ID, nil))
			// A worker's next round also waits until the last one's outcome was passed on.
			testutil.FailErr(t, "pass on the outcome", poller.Outcomes.DeliverPending(t.Context()))
			branch := fixture.claimEnqueued(t, worker.enqueue(t))
			// A copied folder stays with its worker. A mounted view is gone once its
			// round stopped, so the next round gets a new one.
			if same := branch.WorkspaceRoot == first.WorkspaceRoot; same != (kind == "copied") {
				t.Errorf("the next round runs in %s, the stopped one ran in %s", branch.WorkspaceRoot, first.WorkspaceRoot)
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
			return jobs.StopUnderRoot(t.Context(), project, nil, bgprocess.Folder{Dir: folder}, nil, bgprocess.TerminationRootDetached)
		},
		"a job is named with the folder": func(jobs *bgprocess.ProcessLifecycle, folder, handle string) error {
			return jobs.StopUnderRoot(t.Context(), "", nil, bgprocess.Folder{Dir: folder},
				[]bgprocess.RootProcess{{Handle: handle, SessionID: session}}, bgprocess.TerminationRootDetached)
		},
	} {
		for _, complete := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/its jobs ended completely %t", name, complete), func(t *testing.T) {
				fixture := newLayeredWorkerFixture(t, nil)
				task := fixture.claim(t)
				cmd, writer := startWriter(t, task.WorkspaceRoot, "exit 0")
				testutil.FailErr(t, "record command", workspace.BranchProcessRecorder(task.WorkspaceRoot)(incarnationOf(t, cmd)))
				_ = cmd.Wait()

				registry := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
				defer func() { _ = registry.Lifecycle.Close(context.WithoutCancel(t.Context())) }()
				handle, err := registry.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
					SessionID: session, ProjectID: project, CommandLine: "writer", Folder: bgprocess.Folder{Dir: task.WorkspaceRoot}, Continued: true,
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
					return fixture.manager.DestroyWorkerWorkspace(t.Context(), &workspace.Binding{Root: task.WorkspaceRoot, RetainedInRecovery: true})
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
