package command_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

type heldLifetimeBuiltin struct {
	finish  <-chan struct{}
	started chan<- struct{}
}

func (b heldLifetimeBuiltin) Invoke(ctx context.Context, _ commandprogram.OperationRequest, _ commandprogram.Streams) (toolcontract.ProducerResult, error) {
	close(b.started)
	select {
	case <-b.finish:
		return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.EffectNone}, nil
	case <-ctx.Done():
		return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted}, ctx.Err()
	}
}

func TestRecordedProgramRetainsUtilityUntilBackgroundSettlement(t *testing.T) {
	f := newProgramFixture(t)
	entered, finish, released := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var releases atomic.Int32
	original := f.Runtime.Owners
	f.Runtime.Owners = func(tc tools.ToolContext, paths *projectpaths.ProgramPaths, memory *toolcontract.ProgramMemory, admission tooloutput.SpillAdmission) (command.ProgramOwners, error) {
		owners, err := original(tc, paths, memory, admission)
		owners.Builtins = func(command.BuiltinPorts) (map[string]commandprogram.OperationDispatcher, func(), error) {
			return map[string]commandprogram.OperationDispatcher{"cat": heldLifetimeBuiltin{finish: finish, started: entered}}, func() {
				if releases.Add(1) == 1 {
					close(released)
				}
			}, nil
		}
		return owners, err
	}
	_, err := f.call(t, t.Context(), "cat &")
	testutil.FailErr(t, "start actual background utility", err)
	testutil.AwaitClosed(t, "the utility starts", entered)
	if releases.Load() != 0 {
		t.Fatal("utility released while background job owns it")
	}
	close(finish)
	testutil.AwaitClosed(t, "the settled utility is released", released)
	// A subsequent program exercises pruning and settlement without replaying
	// the prior owner's release callback.
	_, err = f.call(t, t.Context(), "true")
	testutil.FailErr(t, "run next program", err)
	if releases.Load() != 2 {
		t.Fatalf("utility lifetimes released %d times; want once per program", releases.Load())
	}
}

func TestRecordedProgramSetupFailureReleasesPlanOnce(t *testing.T) {
	fixture := newProgramFixture(t)
	previous := fixture.Runtime.Owners
	setupErr := errors.New("utility setup failed")
	released := 0
	var memory *toolcontract.ProgramMemory
	fixture.Runtime.Owners = func(tc tools.ToolContext, paths *projectpaths.ProgramPaths, admitted *toolcontract.ProgramMemory, spill tooloutput.SpillAdmission) (command.ProgramOwners, error) {
		memory = admitted
		owners, err := previous(tc, paths, admitted, spill)
		owners.Builtins = func(command.BuiltinPorts) (map[string]commandprogram.OperationDispatcher, func(), error) {
			return nil, func() { released++ }, setupErr
		}
		return owners, err
	}
	_, err := fixture.call(t, t.Context(), "true")
	if !errors.Is(err, setupErr) || released != 1 || memory == nil {
		t.Fatalf("setup error=%v utility release count=%d memory=%v", err, released, memory)
	}
	if used := memory.InUse(); used.Working != 0 || used.State != 0 {
		t.Fatalf("setup retained plan or frame memory: %+v", used)
	}
}

// failingWaits refuses to record a wait once the program has written file.
type failingWaits struct{ file string }

func (w failingWaits) Block(ctx context.Context, _ commandprogram.WaitState) (func(), error) {
	for {
		if _, err := os.Stat(w.file); err == nil {
			return nil, errors.New("wait not recorded")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
}

// A started stage gives its last report on every way out, also when the host
// stops it because it cannot wait for it.
func TestAStageTheHostCannotWaitForStillReports(t *testing.T) {
	requireAppliedBoundary(t)
	admissiontest.Enable(t)
	f := newProgramFixture(t)
	marker := filepath.Join(f.Dir, "tried")
	home, err := os.UserHomeDir()
	testutil.FailErr(t, "find home", err)
	outside := filepath.Join(home, ".paintedwolf-refused-"+filepath.Base(t.TempDir()))
	evaluate := f.Runtime.Evaluate
	f.Runtime.Evaluate = func(ctx context.Context, plan commandsurface.ProgramSnapshot, ports commandprogram.EvaluationPorts) (commandprogram.ProgramOutcome, error) {
		ports.Waits = failingWaits{file: marker}
		return evaluate(ctx, plan, ports)
	}
	var effects tools.ToolInvocationOut
	f.Configure = func(tc *tools.ToolContext) { effects = tools.ToolInvocationOut{}; tc.Effects.Out = &effects }
	_, _ = f.call(t, t.Context(), "timeout 60 external -- /bin/sh -c 'printf no > \"$1\"; printf x > \"$2\"; sleep 60' sh "+outside+" "+marker)
	if _, err := os.Lstat(outside); !os.IsNotExist(err) {
		t.Fatalf("the boundary let the write through: %v", err)
	}
	seen := effects.Facts.Confine
	if !seen.Applied || seen.Refusals.Witness == "" {
		t.Fatalf("the stopped stage reported nothing: %+v", seen)
	}
	if seen.Refusals.Witness == confine.WitnessKernel && len(seen.Refusals.Refusals) == 0 {
		t.Fatalf("a complete report misses the refused write: %+v", seen.Refusals)
	}
}

// What the boundary refused a command counts the same when it finishes in the
// call and when it goes on as a job: while the job runs, after it and in the
// notice of its end.
func TestRefusalsOfACommandCountTheSameAsAJob(t *testing.T) {
	requireAppliedBoundary(t)
	admissiontest.Enable(t)
	home, err := os.UserHomeDir()
	testutil.FailErr(t, "find home", err)
	outside := filepath.Join(home, ".paintedwolf-refused-"+filepath.Base(t.TempDir()))
	count := func(seen confine.SandboxRefusals) (n int) {
		for _, refusal := range seen.Refusals {
			if strings.HasSuffix(refusal.Target, filepath.Base(outside)) {
				n += refusal.Count
			}
		}
		return n
	}
	start := func(t *testing.T, held bool) (f *programFixture, effects *tools.ToolInvocationOut, ended chan bgprocess.Completion, source, reached, release string) {
		t.Helper()
		ended = make(chan bgprocess.Completion, 1)
		registry := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{
			Complete: func(_ context.Context, end bgprocess.Completion) { ended <- end },
		})
		registry.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
		t.Cleanup(func() { _ = registry.Lifecycle.Close(context.WithoutCancel(t.Context())) })
		f = &programFixture{programtest.New(t, programtest.Options{Background: registry})}
		effects = &tools.ToolInvocationOut{}
		f.Configure = func(tc *tools.ToolContext) { tc.Effects.Out = effects }
		reached, release = filepath.Join(f.Dir, "reached"), filepath.Join(f.Dir, "release")
		if !held {
			testutil.FailErr(t, "release", os.WriteFile(release, nil, 0o600))
		}
		refused := `external -- /bin/sh -c 'printf no > "$1"; true' sh ` + outside
		source = refused + "; " + refused + `; external -- /bin/sh -c 'printf x > "$1"; while [ ! -e "$2" ]; do sleep 0.01; done' sh ` + reached + " " + release
		return f, effects, ended, source, reached, release
	}

	f, effects, _, source, _, _ := start(t, false)
	_, err = f.call(t, t.Context(), source)
	testutil.FailErr(t, "run in the call", err)
	// A host that cannot read refusals counts none in either case.
	seen := effects.Facts.Confine.Refusals
	want := count(seen)
	if (want == 0) != (seen.Witness == confine.WitnessUnavailable) {
		t.Fatalf("the boundary reported %+v", seen)
	}

	f, _, ended, source, reached, release := start(t, true)
	clock := programtest.NewManualClock()
	f.Runtime.Clock = clock
	done := make(chan callResult, 1)
	go func() {
		content, err := f.CallArgs(t, t.Context(), map[string]any{"command": source})
		done <- callResult{content, err}
	}()
	for _, err := os.Stat(reached); err != nil; _, err = os.Stat(reached) {
		select {
		case got := <-done:
			t.Fatalf("the command ended early: %+v", got)
		case <-t.Context().Done():
			t.Fatal("the command never got to its last stage")
		case <-time.After(time.Millisecond):
		}
	}
	clock.Advance(toolcontract.ProgramInlineWait)
	got := awaitProgramResult(t, done)
	testutil.FailErr(t, "continue as a job", got.err)
	var running command.RunningProgramResult
	testutil.FailErr(t, "decode the handle", json.Unmarshal([]byte(got.content), &running))
	asJob := func(when string) {
		t.Helper()
		seen, err := f.Background.Output.ReadRawOutput(f.Session, running.Handle, 0)
		testutil.FailErr(t, "read the job", err)
		if n := count(seen.Confinement.Refusals()); n != want {
			t.Errorf("%s: %d refusals, want %d as in the call", when, n, want)
		}
	}
	asJob("while it runs")
	testutil.FailErr(t, "release", os.WriteFile(release, nil, 0o600))
	_, _, err = f.Background.Lifecycle.Wait(t.Context(), f.Session, running.Handle)
	testutil.FailErr(t, "wait for the job", err)
	asJob("after it")
	if n := count(testutil.Receive(t, "the end", ended).Observation.Refusals); n != want {
		t.Errorf("the notice counts %d refusals, want %d as in the call", n, want)
	}
}
