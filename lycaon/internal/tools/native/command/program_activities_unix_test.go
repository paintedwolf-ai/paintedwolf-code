//go:build unix

package command_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"sync"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// programReleaseGate keeps a byte buffered until the child consumes it, even
// when the parent releases the child before it opens the FIFO.
func programReleaseGate(t *testing.T, dir string) (string, func() error) {
	t.Helper()
	path := filepath.Join(dir, "release")
	testutil.FailErr(t, "create release gate", syscall.Mkfifo(path, 0o600))
	gate, err := os.OpenFile(path, os.O_RDWR|syscall.O_NONBLOCK, 0)
	testutil.FailErr(t, "hold release gate", err)
	t.Cleanup(func() { _ = gate.Close() })
	return path, func() error {
		_, err := gate.WriteString("\n")
		return err
	}
}

// A detached job ends after its call returned; the last published snapshot is
// the settled program the receipt reads.
func TestDetachedProgramPublishesItsSettledActivities(t *testing.T) {
	for _, tc := range []struct {
		name  string
		exit  int
		state api.CommandActivityState
	}{{"clean exit", 0, "completed"}, {"failed exit", 1, "failed"}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newProgramFixture(t)
			fifo, release := programReleaseGate(t, f.Dir)
			snapshots := make(chan api.CommandProgramReceipt, 256)
			f.Configure = func(ctx *tools.ToolContext) {
				ctx.Effects.ReportProgress = func(progress api.ToolProgress) {
					if progress.CommandProgram != nil {
						snapshots <- *progress.CommandProgram
					}
				}
			}
			out, err := f.call(t, t.Context(), fmt.Sprintf("external -- /bin/sh -c 'read _ < \"$1\"; exit %d' sh %s &", tc.exit, strconv.Quote(fifo)))
			testutil.FailErr(t, "launch detached job", err)
			outcome := decodeOutcome(t, out)
			if outcome.State != "running" {
				t.Fatalf("call returned a settled program: %s", out)
			}
			testutil.FailErr(t, "release detached job", release())

			var last api.CommandProgramReceipt
			for last.State == "" || last.State == "running" || last.State == "waiting" {
				select {
				case last = <-snapshots:
				case <-t.Context().Done():
					t.Fatalf("no settled snapshot; last state %q", last.State)
				}
			}
			settled, err := f.Recorder.ActivitySummary(t.Context(), f.Session, outcome.ProgramID)
			testutil.FailErr(t, "read settled summary", err)
			if !reflect.DeepEqual(last, settled) {
				t.Fatalf("last snapshot differs from the settled receipt:\nlast    %+v\nsettled %+v", last, settled)
			}
			if len(snapshots) != 0 {
				t.Fatalf("%d snapshots followed settlement", len(snapshots))
			}
			var process *api.CommandActivity
			for i := range settled.Activities {
				if settled.Activities[i].ExecutionCount > 0 && settled.Activities[i].State == tc.state {
					process = &settled.Activities[i]
				}
			}
			if process == nil {
				t.Fatalf("no %s activity for exit %d: %+v", tc.state, tc.exit, settled.Activities)
			}
		})
	}
}

func TestProgramActivitiesUseSettledForegroundExits(t *testing.T) {
	for _, tt := range []struct {
		name, source   string
		status, failed int
		nonzero        int
	}{
		{"unhandled pipeline", "external -- /bin/sh -c 'exit 4' | true", 4, 1, 1},
		{"conditional recovery", "external -- /bin/sh -c 'exit 1' || true", 0, 0, 1},
		{"sequence recovery", "external -- /bin/sh -c 'exit 1'; true", 0, 0, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newProgramFixture(t)
			raw, err := f.call(t, t.Context(), tt.source)
			testutil.FailErr(t, "run activity program", err)
			outcome := decodeOutcome(t, raw)
			if outcome.Status != tt.status || outcome.State != "completed" || outcome.Refusal != nil || len(outcome.NonzeroExecutions) != tt.nonzero {
				t.Fatalf("unexpected program outcome: %+v", outcome)
			}
			summary, err := f.Recorder.ActivitySummary(t.Context(), f.Session, outcome.ProgramID)
			testutil.FailErr(t, "read activity summary", err)
			if len(summary.Activities) != 1 || summary.Activities[0].FailedCount != tt.failed {
				t.Fatalf("activities = %+v, want one row and %d failed executions", summary.Activities, tt.failed)
			}
		})
	}
}

func TestProgramActivitiesUseFinalStatusForUnrecordedControl(t *testing.T) {
	for _, tt := range []struct {
		source        string
		activityState api.CommandActivityState
	}{
		{"false", "failed"},
		{"false || true", "completed"},
	} {
		t.Run(tt.source, func(t *testing.T) {
			f := newProgramFixture(t)
			raw, err := f.call(t, t.Context(), tt.source)
			testutil.FailErr(t, "run local control program", err)
			outcome := decodeOutcome(t, raw)
			page, err := f.Recorder.ReadProgramPage(t.Context(), f.Session, outcome.ProgramID, "", 10)
			testutil.FailErr(t, "read local control activities", err)
			if len(page.Executions) != 0 || len(page.Activities) != 1 || page.Activities[0].State != tt.activityState {
				t.Fatalf("local control projected as %+v with %d execution rows", page.Activities, len(page.Executions))
			}
		})
	}
}

type recordingEffectSink struct {
	mu      sync.Mutex
	effects []tools.ProgramEffects
}

func (s *recordingEffectSink) AppendProgramEffects(_ context.Context, _, _ string, effects tools.ProgramEffects) {
	s.mu.Lock()
	s.effects = append(s.effects, effects)
	s.mu.Unlock()
}

type noopCommandWindowSource struct{}

func (noopCommandWindowSource) OpenCommandWindow(context.Context, sourceledger.CommandWindowInput) (*sourceledger.OpenCommandWindow, error) {
	return nil, nil
}

func (noopCommandWindowSource) PlaceScratch(context.Context, string, string, string) error {
	return nil
}

// A detached & job that starts an external process after foreground evaluation
// ended runs unobserved; when supervision finishes the job, that observation
// gap must still be recorded through ProgramEffectSink.
func TestDetachedExternalLaunchAfterEvaluationRecordsObservation(t *testing.T) {
	f := newProgramFixture(t)
	sink := &recordingEffectSink{}
	f.Runtime.Effects = sink

	enteredGate := make(chan struct{}, 1)
	releaseGate := make(chan struct{})
	origOwners := f.Runtime.Owners
	f.Runtime.Owners = func(tc tools.ToolContext, paths *projectpaths.ProgramPaths, mem *toolcontract.ProgramMemory, spill tooloutput.SpillAdmission) (command.ProgramOwners, error) {
		owners, err := origOwners(tc, paths, mem, spill)
		if err != nil {
			return owners, err
		}
		spec := catalogSpec("tail")
		owners.Natives["tail"] = command.NativeOperation{
			Tool: "read",
			Prepare: func(_ context.Context, _ *projectpaths.ProgramPaths, _ commandprogram.Dispatch, req commandprogram.OperationRequest) (command.NativePrepared, error) {
				bound, err := commandprogram.CatalogBinder{}.Bind(spec, req.Argv)
				if err != nil {
					return command.NativePrepared{}, err
				}
				return command.NativePrepared{
					Mode:   "read",
					Review: bound.Review("read"),
					Invoke: func(ctx context.Context, _ tools.ToolContext, _ commandprogram.Streams) (toolcontract.ProducerResult, error) {
						select {
						case enteredGate <- struct{}{}:
						default:
						}
						select {
						case <-releaseGate:
							return toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.EffectNone}, nil
						case <-ctx.Done():
							return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, ctx.Err()
						}
					},
				}, nil
			},
		}
		return owners, nil
	}

	settled := make(chan struct{}, 1)
	f.Configure = func(ctx *tools.ToolContext) {
		ctx.Source.Commands = noopCommandWindowSource{}
		ctx.Source.Roots = []projectroot.RootRef{{ID: "root-1", Path: f.Dir, IsPrimary: true}}
		ctx.Source.ActiveRootID = "root-1"
		ctx.Effects.ReportProgress = func(progress api.ToolProgress) {
			if progress.CommandProgram != nil && !progress.CommandProgram.State.IsActive() {
				select {
				case settled <- struct{}{}:
				default:
				}
			}
		}
	}

	out, err := f.call(t, t.Context(), "tail && external -- /bin/sh -c true &")
	testutil.FailErr(t, "launch detached delayed external job", err)
	outcome := decodeOutcome(t, out)
	if outcome.State != "running" {
		t.Fatalf("call returned a settled program: %s", out)
	}

	select {
	case <-enteredGate:
	case <-t.Context().Done():
		t.Fatal("detached job never reached native gate")
	}
	close(releaseGate)
	select {
	case <-settled:
	case <-t.Context().Done():
		t.Fatal("detached job did not settle")
	}

	sink.mu.Lock()
	defer sink.mu.Unlock()
	for _, eff := range sink.effects {
		if eff.Observation != nil {
			return
		}
	}
	t.Fatalf("no late Observation effect recorded after detached external launch; effects=%+v", sink.effects)
}
