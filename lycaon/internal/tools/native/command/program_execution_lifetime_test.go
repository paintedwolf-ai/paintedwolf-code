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
	confinefixture "github.com/lycaon/lycaon/internal/testsetup/confine"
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
type failingWaits struct {
	file     string
	sentinel error
	injected *atomic.Bool
}

func (w failingWaits) Block(ctx context.Context, _ commandprogram.WaitState) (func(), error) {
	for {
		if _, err := os.Stat(w.file); err == nil {
			w.injected.Store(true)
			return nil, w.sentinel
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
	t.Cleanup(func() { _ = os.Remove(outside) })
	sentinel := errors.New("wait not recorded")
	var injected atomic.Bool
	evaluate := f.Runtime.Evaluate
	f.Runtime.Evaluate = func(ctx context.Context, plan commandsurface.ProgramSnapshot, ports commandprogram.EvaluationPorts) (commandprogram.ProgramOutcome, error) {
		ports.Waits = failingWaits{file: marker, sentinel: sentinel, injected: &injected}
		return evaluate(ctx, plan, ports)
	}
	var effects tools.ToolInvocationOut
	f.Configure = func(tc *tools.ToolContext) { effects = tools.ToolInvocationOut{}; tc.Effects.Out = &effects }
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	out, callErr := f.call(t, ctx, "timeout 60 external -- /bin/sh -c 'printf no > \"$1\"; printf x > \"$2\"; sleep 60' sh "+outside+" "+marker)
	testutil.FailErr(t, "report the program the host could not wait for", callErr)
	if outcome := decodeOutcome(t, out); outcome.Status == 0 || outcome.Refusal == nil {
		t.Fatalf("expected a refused outcome when host wait registration fails: %s", out)
	}
	if !injected.Load() {
		t.Fatal("wait refusal fault was never injected")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("stage never reached marker before wait refusal: %v", err)
	}
	if _, err := os.Lstat(outside); !os.IsNotExist(err) {
		t.Fatalf("the boundary let the write through: %v", err)
	}
	seen := effects.Facts.Confine
	if !seen.Applied || seen.Refusals.Witness == "" {
		t.Fatalf("the stopped stage reported nothing: %+v", seen)
	}
	if seen.Refusals.Witness == confine.WitnessKernel {
		if reports := countStageReports(outside, seen.Refusals, seen.GitTransports); reports.refusals == 0 {
			t.Fatalf("a complete report misses the refused write to %s: %+v", outside, seen.Refusals)
		}
	}
}

func TestInvokeNativeReleasesPreparationOnBindingChangeAndAdmissionRefusal(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode string
	}{
		{"binding changed after approval", "binding_change"},
		{"admission refusal after prepare", "admission_refusal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var prepared, released atomic.Int32
			var memory *toolcontract.ProgramMemory
			f := &programFixture{programtest.New(t, programtest.Options{
				Natives: func(string) map[string]command.NativeOperation {
					return map[string]command.NativeOperation{
						"head": {
							Tool: "read",
							Prepare: func(ctx context.Context, paths *projectpaths.ProgramPaths, _ commandprogram.Dispatch, req commandprogram.OperationRequest) (command.NativePrepared, error) {
								callNum := prepared.Add(1)
								var releaseMem func()
								if memory != nil {
									var err error
									releaseMem, err = memory.Reserve(ctx, 1024)
									if err != nil {
										return command.NativePrepared{}, err
									}
								}
								cmdName := "head"
								if tc.mode == "binding_change" && callNum > 1 {
									cmdName = "head-changed"
								}
								var checkAdmission func(context.Context) error
								if tc.mode == "admission_refusal" {
									checkAdmission = func(context.Context) error { return errors.New("admission refused") }
								}
								return command.NativePrepared{
									Tool:           "read",
									Command:        cmdName,
									Review:         commandprogram.ArgvReview{Command: cmdName},
									CheckAdmission: checkAdmission,
									Release: func() {
										released.Add(1)
										if releaseMem != nil {
											releaseMem()
										}
									},
									Invoke: func(context.Context, tools.ToolContext, commandprogram.Streams) (toolcontract.ProducerResult, error) {
										return toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.EffectNone}, nil
									},
								}, nil
							},
						},
					}
				},
			})}
			owners := f.Runtime.Owners
			f.Runtime.Owners = func(tc tools.ToolContext, paths *projectpaths.ProgramPaths, mem *toolcontract.ProgramMemory, admission tooloutput.SpillAdmission) (command.ProgramOwners, error) {
				memory = mem
				return owners(tc, paths, mem, admission)
			}
			out, err := f.call(t, t.Context(), "printf 'x\\n' | head -n 1")
			testutil.FailErr(t, "report the refused program", err)
			if outcome := decodeOutcome(t, out); outcome.Status == 0 || outcome.Refusal == nil {
				t.Fatalf("%s: expected a refused outcome: %s", tc.name, out)
			}
			if prepared.Load() < 2 {
				t.Fatalf("%s: prepared=%d, want at least 2 (preflight + reviewed)", tc.name, prepared.Load())
			}
			if released.Load() != prepared.Load() {
				t.Fatalf("%s: released=%d != prepared=%d (preparation leaked)", tc.name, released.Load(), prepared.Load())
			}
			if memory != nil {
				if used := memory.InUse(); used.Working != 0 || used.State != 0 {
					t.Fatalf("%s: memory in use after failure = %+v, want 0", tc.name, used)
				}
			}
		})
	}
}

// stageReports is how often a command's stages were refused the one write, and
// how many Git transports they reported.
type stageReports struct{ refusals, transports int }

func countStageReports(target string, refused confine.SandboxRefusals, transports []confine.GitTransportObservation) stageReports {
	n := stageReports{transports: len(transports)}
	for _, refusal := range refused.Refusals {
		if strings.HasSuffix(refusal.Target, filepath.Base(target)) {
			n.refusals += refusal.Count
		}
	}
	return n
}

// gitTransportOperation is a fixture owner that runs the bundled Git, whose
// transport the host reports.
func gitTransportOperation() command.NativeOperation {
	op := firstLineOperation()
	prepare := op.Prepare
	op.Prepare = func(ctx context.Context, paths *projectpaths.ProgramPaths, dispatch commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
		prepared, err := prepare(ctx, paths, dispatch, request)
		invoke := prepared.Invoke
		prepared.Invoke = func(ctx context.Context, tc tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
			_, release, err := command.BindAgentLaunch(ctx, tc, "git", "git ls-remote origin", nil)
			if err != nil {
				return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectNone}, err
			}
			release(ctx, tools.AgentLaunchOutcome{GitTransport: &confine.GitTransportObservation{Cause: confine.GitTransportCauseEndpointDenied}})
			return invoke(ctx, tc, streams)
		}
		return prepared, err
	}
	return op
}

// What the stages of a command report counts the same when it finishes in the
// call and when it goes on as a job: in the call's result, while the job runs,
// after it and in the notice of its end.
func TestReportsOfACommandCountTheSameAsAJob(t *testing.T) {
	requireAppliedBoundary(t)
	confinefixture.RequireRefusalReports(t)
	admissiontest.Enable(t)
	home, err := os.UserHomeDir()
	testutil.FailErr(t, "find home", err)
	outside := filepath.Join(home, ".paintedwolf-refused-"+filepath.Base(t.TempDir()))
	start := func(t *testing.T, held bool) (f *programFixture, effects *tools.ToolInvocationOut, ended chan bgprocess.Completion, source, reached, release string) {
		t.Helper()
		ended = make(chan bgprocess.Completion, 1)
		registry := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{
			Complete: func(_ context.Context, end bgprocess.Completion) { ended <- end },
		})
		registry.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
		t.Cleanup(func() { _ = registry.Lifecycle.Close(context.WithoutCancel(t.Context())) })
		f = &programFixture{programtest.New(t, programtest.Options{Background: registry, Natives: func(string) map[string]command.NativeOperation {
			return map[string]command.NativeOperation{"head": gitTransportOperation()}
		}})}
		effects = &tools.ToolInvocationOut{}
		f.Configure = func(tc *tools.ToolContext) { tc.Effects.Out = effects }
		reached, release = filepath.Join(f.Dir, "reached"), filepath.Join(f.Dir, "release")
		if !held {
			testutil.FailErr(t, "release", os.WriteFile(release, nil, 0o600))
		}
		refused := `external -- /bin/sh -c 'printf no > "$1"; true' sh ` + outside
		git := `printf 'x\n' | head -n 1`
		source = git + "; " + refused + "; " + refused + `; external -- /bin/sh -c 'printf x > "$1"; while [ ! -e "$2" ]; do sleep 0.01; done' sh ` + reached + " " + release + "; " + git
		return f, effects, ended, source, reached, release
	}
	inCall := func(effects *tools.ToolInvocationOut) stageReports {
		seen := effects.Facts.Confine
		return countStageReports(outside, seen.Refusals, seen.GitTransports)
	}

	f, effects, _, source, _, _ := start(t, false)
	_, err = f.call(t, t.Context(), source)
	testutil.FailErr(t, "run in the call", err)
	whole := inCall(effects)
	if whole.refusals == 0 || whole.transports != 2 {
		t.Fatalf("the call shows %+v of %+v", whole, effects.Facts.Confine)
	}
	// The second Git runs when the command is released.
	soFar := stageReports{refusals: whole.refusals, transports: 1}

	f, effects, ended, source, reached, release := start(t, true)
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
	if n := inCall(effects); n != soFar {
		t.Errorf("the call that goes on shows %+v, want %+v", n, soFar)
	}
	var running command.RunningProgramResult
	testutil.FailErr(t, "decode the handle", json.Unmarshal([]byte(got.content), &running))
	asJob := func(when string, want stageReports) {
		t.Helper()
		seen, err := f.Background.Output.ReadRawOutput(f.Session, running.Handle, 0)
		testutil.FailErr(t, "read the job", err)
		if n := countStageReports(outside, seen.Confinement.Refusals(), seen.Confinement.GitTransports()); n != want {
			t.Errorf("%s: %+v, want %+v", when, n, want)
		}
	}
	asJob("while it runs", soFar)
	testutil.FailErr(t, "release", os.WriteFile(release, nil, 0o600))
	_, _, err = f.Background.Lifecycle.Wait(t.Context(), f.Session, running.Handle)
	testutil.FailErr(t, "wait for the job", err)
	asJob("after it", whole)
	end := testutil.Receive(t, "the end", ended).Observation
	if n := countStageReports(outside, end.Refusals, end.GitTransports); n != whole {
		t.Errorf("the notice shows %+v, want %+v", n, whole)
	}
}
