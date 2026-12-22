package command_test

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/native/textutil"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// Status reporting must not launch another process between a wait and the next job.
func newSignalFixture(t *testing.T) *windowFixture {
	t.Helper()
	f := newWindowFixture(t, sourceledger.Timing{})
	text, err := textutil.NewOwners(native.ExecutionRevisions{Boundary: f.Boundary}, f.Recorder)
	testutil.FailErr(t, "bind native text utilities", err)
	base := f.Runtime.Owners
	f.Runtime.Owners = func(tc tools.ToolContext, paths *projectpaths.ProgramPaths, memory *toolcontract.ProgramMemory, admission tooloutput.SpillAdmission) (command.ProgramOwners, error) {
		owners, err := base(tc, paths, memory, admission)
		owners.Builtins = func(p command.BuiltinPorts) (map[string]commandprogram.OperationDispatcher, func(), error) {
			spills := &textutil.Spills{}
			return text.Builtins(textutil.Ports{
				ToolContext: p.ToolContext, Memory: p.Memory, Admission: p.Admission,
				Nested: p.Nested, Publication: p.Publication, Spills: spills,
			}), func() { _ = spills.Close() }, nil
		}
		return owners, err
	}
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
			fixtures := make([]*windowFixture, concurrentPrograms)
			for i := range fixtures {
				fixtures[i] = newSignalFixture(t)
			}
			outcomes := make([]command.ProgramOutcome, concurrentPrograms)
			var wg sync.WaitGroup
			for i, f := range fixtures {
				wg.Add(1)
				go func() {
					defer wg.Done()
					outcomes[i] = f.run(t, program)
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

// The launch is held before its process exists, so the job is listed with nothing to
// signal yet. Its stop still has to decide the status, and no process may start after.
func TestProgramKillBeforeTheProcessStartsReportsItsSignal(t *testing.T) {
	f := newSignalFixture(t)
	release := make(chan struct{})
	var once sync.Once
	open := func() { once.Do(func() { close(release) }) }
	t.Cleanup(open)
	held := make(chan struct{})
	var heldOnce sync.Once
	f.opener.before = func(ctx context.Context) error {
		heldOnce.Do(func() { close(held) })
		select {
		case <-release:
		case <-ctx.Done():
		}
		return ctx.Err()
	}
	done := f.StartCall(t, `external -- /bin/sh -c 'echo ran > started.txt' & wait %1; printf 'job:%s\n' "$?"; test -e started.txt; printf 'started:%s\n' "$?"`)
	programtest.BeforeReturn(t, done, "the launch reaches its hold", held)
	content, err := f.Call(t, t.Context(), `kill %1`)
	testutil.FailErr(t, "kill the held job", err)
	if got := decodeOutcome(t, content); got.Status != 0 {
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
	if got := decodeOutcome(t, content); got.Stdout != "job:143\nstarted:1\n" {
		t.Fatalf("held job outcome: %+v", got)
	}
}
