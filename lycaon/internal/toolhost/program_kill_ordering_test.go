package toolhost

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

// Status reporting must not launch another process between a wait and the next job.
func newSignalFixture(t *testing.T, window *heldLaunchWindow) *programtest.Fixture {
	t.Helper()
	repochangetest.Acquire(t)
	f := newComposedProgramFixture(t)
	ledger := f.AttachLedger(t, sourceledger.Timing{})
	if window != nil {
		window.CommandWindowOpener = ledger.Commands
		configure := f.Configure
		f.Configure = func(tc *tools.ToolContext) {
			configure(tc)
			tc.Source.Commands = window
		}
	}
	f.Runtime.ParkThreshold = time.Hour
	return f
}

// A lost signal lets the job finish on its own and report 0, so the status decides
// this and no deadline does. The held threshold keeps load from parking the wait.
func TestProgramKillRightAfterBackgroundReportsItsSignal(t *testing.T) {
	const concurrentPrograms = 16
	for name, job := range map[string]string{
		"native":   "sleep 30",
		"external": "external -- /bin/sleep 30",
	} {
		t.Run(name, func(t *testing.T) {
			program := job + ` & kill %1; wait %1; printf 'job:%s\n' "$?"; ` +
				job + ` & p=$!; kill "$p"; wait "$p"; printf 'pid:%s\n' "$?"; ` +
				job + ` & kill %%; wait; printf 'bare:%s\n' "$?"`
			fixtures := make([]*programtest.Fixture, concurrentPrograms)
			for i := range fixtures {
				fixtures[i] = newSignalFixture(t, nil)
			}
			outcomes := make([]command.ProgramOutcome, concurrentPrograms)
			var wg sync.WaitGroup
			for i, f := range fixtures {
				wg.Add(1)
				go func() {
					defer wg.Done()
					outcomes[i], _ = f.RunToCompletion(t, program)
				}()
			}
			wg.Wait()
			for i, outcome := range outcomes {
				f := fixtures[i]
				page, err := f.Recorder.ReadProgramPage(t.Context(), f.Session, outcome.ProgramID, "", 50)
				testutil.FailErr(t, "read wait receipts", err)
				var waits []int
				for _, child := range page.Executions {
					if child.NativeCommand == "wait" && child.StatusCode != nil {
						waits = append(waits, *child.StatusCode)
					}
				}
				if !slices.Equal(waits, []int{143, 143, 0}) || outcome.NativeGaps != 0 || outcome.Stdout != "job:143\npid:143\nbare:0\n" {
					t.Errorf("program %d wait statuses %v, outcome %+v", i, waits, outcome)
				}
			}
		})
	}
}

type heldLaunchWindow struct {
	sourceledger.CommandWindowOpener
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (w *heldLaunchWindow) OpenCommandWindow(ctx context.Context, in sourceledger.CommandWindowInput) (*sourceledger.OpenCommandWindow, error) {
	w.once.Do(func() { close(w.entered) })
	select {
	case <-w.release:
		return w.CommandWindowOpener.OpenCommandWindow(ctx, in)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// The launch is held before its process exists, so the job is listed with nothing to
// signal yet. Its stop still has to decide the status, and no process may start after.
func TestProgramKillBeforeTheProcessStartsReportsItsSignal(t *testing.T) {
	window := &heldLaunchWindow{entered: make(chan struct{}), release: make(chan struct{})}
	open := sync.OnceFunc(func() { close(window.release) })
	t.Cleanup(open)
	f := newSignalFixture(t, window)
	done := f.StartCall(t, `external -- /bin/sh -c 'echo ran > started.txt' & wait %1; printf 'job:%s\n' "$?"; test -e started.txt; printf 'started:%s\n' "$?"`)
	programtest.BeforeReturn(t, done, "the launch reaches its hold", window.entered)
	content, err := f.Call(t, t.Context(), `kill %1`)
	testutil.FailErr(t, "kill the held job", err)
	if got := decodeProgramOutcome(t, content); got.Status != 0 {
		t.Fatalf("kill outcome: %+v", got)
	}
	jobs := f.Runtime.Supervisor.Jobs(f.Session, testdbseed.DefaultProjectID)
	testutil.WaitFor(t, "no job is live", func() bool {
		live, err := jobs.List(t.Context())
		return err == nil && len(live) == 0
	})
	// The rest of the program may launch through the same window.
	open()
	content, err = done.Result(t)
	testutil.FailErr(t, "run the held program", err)
	if got := decodeProgramOutcome(t, content); got.Stdout != "job:143\nstarted:1\n" {
		t.Fatalf("held job outcome: %+v", got)
	}
}
