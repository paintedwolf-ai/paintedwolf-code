package programstages

import (
	"context"
	"io"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/testutil"
)

// stageLease reports refusals the test records, as a kernel feed would.
type stageLease struct {
	mu       sync.Mutex
	refusals []confine.SandboxRefusal
}

func (l *stageLease) Refusals() confine.SandboxRefusals {
	l.mu.Lock()
	defer l.mu.Unlock()
	return confine.SandboxRefusals{Witness: confine.WitnessKernel, Refusals: append([]confine.SandboxRefusal(nil), l.refusals...)}
}

func (l *stageLease) ObservedHosts() []confine.EgressHost                 { return nil }
func (l *stageLease) OnListening(func(port uint16)) func(context.Context) { return nil }
func (l *stageLease) HostsOmitted() int                                   { return 0 }

func (l *stageLease) LineageID() string { return "" }

func (l *stageLease) refuse(target string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.refusals = append(l.refusals, confine.SandboxRefusal{Operation: "network-bind", Target: target, Count: 1, Recovery: confine.RecoverHostExecution})
}

// failed is how a refused stage of program ends when it fails.
func failed(program, operation string) bgprocess.StageEnd {
	refusals := confine.SandboxRefusals{Witness: confine.WitnessKernel, Refusals: []confine.SandboxRefusal{
		{Operation: operation, Target: "com.example.agent", Process: program, Count: 1, Recovery: confine.RecoverHostExecution},
	}}
	return bgprocess.StageEnd{Refusals: refusals, Programs: confine.ProgramRefusals{Failed: confine.RefusedPrograms{
		{Program: program, Commands: []string{program + " --run"}, Refusals: refusals},
	}}}
}

func confinedStage(lease bgprocess.StageLease) bgprocess.ProgramStage {
	return bgprocess.ProgramStage{Boundary: confine.Boundary{Applied: true}, Lease: lease}
}

// continueAsJob binds tracker to a program job that runs until the test ends.
func continueAsJob(t *testing.T, registry *bgprocess.Registry, tracker *Tracker) string {
	t.Helper()
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	handle, err := tracker.Bind(func(history bgprocess.ProgramHistory, _ confine.SandboxRefusals) (string, error) {
		return registry.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
			SessionID: "session", CommandLine: "colima start", OriginTool: "command", ToolCallID: "call", History: history,
			Run: func(ctx context.Context, _, _ io.Writer) (bgprocess.ProgramJobResult, error) {
				select {
				case <-release:
				case <-ctx.Done():
				}
				return bgprocess.ProgramJobResult{}, nil
			},
		})
	}, func(handle string) *Job {
		return JobOf(context.WithoutCancel(t.Context()), registry, "session", handle)
	})
	testutil.FailErr(t, "continue program as a job", err)
	return handle
}

func refusalNotices() (bgprocess.Hooks, chan bgprocess.RefusalNotice) {
	notices := make(chan bgprocess.RefusalNotice, 8)
	return bgprocess.Hooks{Refused: func(_ context.Context, notice bgprocess.RefusalNotice) {
		notices <- notice
	}}, notices
}

func nextNotice(t *testing.T, notices chan bgprocess.RefusalNotice) bgprocess.RefusalNotice {
	t.Helper()
	select {
	case notice := <-notices:
		return notice
	case <-t.Context().Done():
		t.Fatal("no refusal notice arrived")
		return bgprocess.RefusalNotice{}
	}
}

func TestContinuedProgramCarriesItsForegroundStages(t *testing.T) {
	hooks, _ := refusalNotices()
	registry := bgprocess.NewRegistry(bgprocess.DefaultConfig(), hooks)
	tracker := &Tracker{}
	ctx := WithTracker(t.Context(), tracker)

	settled := &stageLease{}
	settleFirst := Attach(ctx, confinedStage(settled))
	settled.refuse("/Users/person/.lima/colima/lima.sock")
	settleFirst(bgprocess.StageEnd{Refusals: settled.Refusals(), Network: []confine.EgressHost{{Host: "github.com", Port: 443}}})

	running := &stageLease{}
	settleRunning := Attach(ctx, confinedStage(running))
	running.refuse("/Users/person/.lima/colima/ha.sock")

	handle := continueAsJob(t, registry, tracker)

	snapshot, err := registry.Output.ReadRawOutput("session", handle, 0)
	testutil.FailErr(t, "read job output", err)
	if !snapshot.Confinement.Boundary.Applied {
		t.Fatal("continued job reported confined: false")
	}
	if got := snapshot.Confinement.Refusals().Refusals; len(got) != 2 {
		t.Fatalf("job refusals = %+v, want the settled and the running stage's", got)
	}
	if got := snapshot.Confinement.Network(); len(got) != 1 {
		t.Fatalf("job network = %+v, want the settled stage's", got)
	}

	settleRunning(bgprocess.StageEnd{Refusals: running.Refusals()})
	settleRunning(bgprocess.StageEnd{})
	snapshot, err = registry.Output.ReadRawOutput("session", handle, 0)
	testutil.FailErr(t, "read job output after settle", err)
	if got := snapshot.Confinement.Refusals().Refusals; len(got) != 2 {
		t.Fatalf("settling the handed-over stage lost refusals: %+v", got)
	}
}

func TestAJobHearsOfAFailureWhenItsProgramGoesOn(t *testing.T) {
	hooks, notices := refusalNotices()
	registry := bgprocess.NewRegistry(bgprocess.DefaultConfig(), hooks)
	tracker := &Tracker{}
	ctx := WithTracker(t.Context(), tracker)
	Attach(ctx, confinedStage(&stageLease{}))(failed("probe", "mach-lookup"))
	running := Attach(ctx, confinedStage(&stageLease{}))
	handle := continueAsJob(t, registry, tracker)

	untold := func(want int) {
		t.Helper()
		if _, _, got, ok := registry.RefusalObservation("session", handle); !ok || got != want {
			t.Fatalf("untold failures = %d (%t), want %d", got, ok, want)
		}
	}
	tracker.WentOn()
	untold(0) // the result that names the job told of it

	running(failed("signer", "mach-lookup"))
	untold(0)
	Attach(ctx, confinedStage(&stageLease{}))
	nextNotice(t, notices)
	untold(1)
}

// A parked program is ended for its agent only by a refused stage that failed,
// and only once the program goes on after it.
func TestAParkedProgramSignalsWhenItGoesOnAfterAFailure(t *testing.T) {
	refused := &stageLease{}
	refused.refuse("/dev/bpf0")
	succeeded := bgprocess.StageEnd{Refusals: refused.Refusals()}
	stage := func(end bgprocess.StageEnd) func(context.Context, *Tracker) {
		return func(ctx context.Context, _ *Tracker) { Attach(ctx, confinedStage(&stageLease{}))(end) }
	}
	wait := func(_ context.Context, tracker *Tracker) { tracker.WentOn() }
	for _, tc := range []struct {
		name    string
		steps   []func(context.Context, *Tracker)
		signals int
	}{
		{"a refusal while it runs", []func(context.Context, *Tracker){func(ctx context.Context, _ *Tracker) { Attach(ctx, confinedStage(refused)) }, wait}, 0},
		{"a refused stage that succeeds", []func(context.Context, *Tracker){stage(succeeded), wait, stage(succeeded)}, 0},
		{"a failure at the end", []func(context.Context, *Tracker){stage(failed("probe", "mach-lookup"))}, 0},
		{"a failure before a wait", []func(context.Context, *Tracker){stage(failed("probe", "mach-lookup")), wait}, 1},
		{"a failure before another stage", []func(context.Context, *Tracker){stage(failed("probe", "mach-lookup")), stage(succeeded)}, 1},
		{"a loop of the same failure", []func(context.Context, *Tracker){stage(failed("probe", "mach-lookup")), wait, stage(failed("probe", "mach-lookup")), wait}, 1},
	} {
		for _, parkedAt := range []int{0, len(tc.steps)} {
			tracker := &Tracker{}
			ctx := WithTracker(t.Context(), tracker)
			signal := make(chan struct{}, 4)
			for i := range len(tc.steps) + 1 {
				if i == parkedAt {
					tracker.OnWentOn(func() { signal <- struct{}{} })
				}
				if i < len(tc.steps) {
					tc.steps[i](ctx, tracker)
				}
			}
			for range tc.signals {
				select {
				case <-signal:
				case <-t.Context().Done():
					t.Fatalf("%s, parked at step %d: no signal", tc.name, parkedAt)
				}
			}
			if len(signal) != 0 {
				t.Errorf("%s, parked at step %d: signaled too often", tc.name, parkedAt)
			}
		}
	}
}
