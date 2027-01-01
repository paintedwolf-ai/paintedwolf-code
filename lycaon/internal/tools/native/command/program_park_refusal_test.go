package command_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/native/command/programstages"
	"github.com/lycaon/lycaon/pkg/api"
)

// refusedLease is the sandbox of a program that was refused one thing.
type refusedLease struct{ refusals confine.SandboxRefusals }

func (l refusedLease) Refusals() confine.SandboxRefusals         { return l.refusals }
func (refusedLease) ObservedHosts() []confine.EgressHost         { return nil }
func (refusedLease) OnListening(func()) bool                     { return true }
func (refusedLease) Listening(context.Context) ([]uint16, error) { return nil, nil }
func (refusedLease) HostsOmitted() int                           { return 0 }
func (refusedLease) LineageID() string                           { return "" }
func (l refusedLease) end(failed bool) bgprocess.StageEnd {
	end := bgprocess.StageEnd{Refusals: l.refusals}
	if failed {
		end.Programs.Failed = confine.RefusedPrograms{{Program: "viewer", Commands: []string{"viewer --demo"}, Refusals: l.refusals}}
	}
	return end
}

// A parked command is woken by a refused program only if that program failed and
// the command goes on without it. A refusal alone, a success after it, an end of
// the command, and a card that is open change nothing about the wait.
func TestAParkedCommandWakesOnlyForAFailureItGoesOnAfter(t *testing.T) {
	lease := refusedLease{confine.SandboxRefusals{Witness: confine.WitnessKernel, Refusals: []confine.SandboxRefusal{
		{Operation: "mach-register", Target: "com.example.viewer", Process: "viewer", Count: 1, Recovery: confine.RecoverHostExecution},
	}}}
	start := func(ctx context.Context) programstages.Settler {
		return programstages.Attach(ctx, bgprocess.ProgramStage{Boundary: confine.Boundary{Applied: true}, Lease: lease})
	}
	for _, tc := range []struct {
		name  string
		steps func(ctx context.Context, clock *programtest.ManualClock, block func())
		wakes bool
	}{
		{"the refused program runs on beside others", func(ctx context.Context, _ *programtest.ManualClock, block func()) {
			start(ctx)
			start(ctx)
			block()
		}, false},
		{"the refused program succeeds", func(ctx context.Context, _ *programtest.ManualClock, block func()) {
			start(ctx)(lease.end(false))
			start(ctx)
			block()
		}, false},
		{"the refused program fails and ends the command", func(ctx context.Context, _ *programtest.ManualClock, _ func()) {
			start(ctx)(lease.end(true))
		}, false},
		{"a person decides for three hours", func(ctx context.Context, clock *programtest.ManualClock, block func()) {
			response, err := hitl.WaitForCheckpoint(ctx, answerAfter{clock, 3 * time.Hour}, "card")
			if err != nil || response == nil {
				panic(fmt.Sprintf("the card's answer: %+v, %v", response, err))
			}
			start(ctx)(lease.end(false))
			block()
		}, false},
		{"another program starts after the failure", func(ctx context.Context, _ *programtest.ManualClock, _ func()) {
			start(ctx)(lease.end(true))
			start(ctx)
		}, true},
		{"the command waits after the failure", func(ctx context.Context, _ *programtest.ManualClock, block func()) {
			start(ctx)(lease.end(true))
			block()
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := programtest.NewManualClock()
			f := newParkFixture(t, programtest.NewWaitingProgram(clock, nil))
			parked, finish := make(chan struct{}), make(chan struct{})
			f.Runtime.Evaluate = func(ctx context.Context, _ commandsurface.ProgramSnapshot, ports commandprogram.EvaluationPorts) (commandprogram.ProgramOutcome, error) {
				block := func() {
					unblock, err := ports.Waits.Block(ctx, programtest.SleepState(600*time.Second)(clock.Now()))
					if err == nil {
						unblock()
					}
				}
				unblock, err := ports.Waits.Block(ctx, programtest.SleepState(600*time.Second)(clock.Now()))
				if err != nil {
					return commandprogram.ProgramOutcome{}, err
				}
				<-parked
				unblock()
				tc.steps(ctx, clock, block)
				if tc.wakes {
					<-finish
				}
				return commandprogram.ProgramOutcome{}, nil
			}
			result := <-f.start(t, map[string]any{"command": "viewer --demo"})
			testutil.FailErr(t, "park the command", result.err)
			recorded := <-f.parking.parked
			close(parked)
			settled := <-recorded.settled
			testutil.FailErr(t, "end the wait", settled.err)
			if !tc.wakes {
				if outcome := decodeOutcome(t, settled.result); outcome.State != "completed" || outcome.Status != 0 {
					t.Fatalf("the wait ended with %s", settled.result)
				}
				return
			}
			var running command.RunningProgramResult
			testutil.FailErr(t, "decode running command", json.Unmarshal([]byte(settled.result), &running))
			close(finish)
			if running.State != "running" || running.Handle == "" {
				t.Fatalf("the wait ended with %s", settled.result)
			}
			_, _, err := f.Background.Lifecycle.Wait(t.Context(), f.Session, running.Handle)
			testutil.FailErr(t, "the command finishes", err)
		})
	}
}

// answerAfter is a card that is answered once the clock has moved on by wait.
type answerAfter struct {
	clock *programtest.ManualClock
	wait  time.Duration
}

func (a answerAfter) PollCheckpoint(context.Context, string) (*hitl.CheckpointResponse, error) {
	a.clock.Advance(a.wait)
	return &hitl.CheckpointResponse{Status: api.CheckpointStatusApproved}, nil
}
