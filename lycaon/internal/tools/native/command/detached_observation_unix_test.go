//go:build unix

package command_test

import (
	"context"
	"sync"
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

type recordingEffectSink struct {
	mu      sync.Mutex
	effects []tools.ProgramEffects
	seen    chan struct{}
}

func (s *recordingEffectSink) AppendProgramEffects(_ context.Context, _, _ string, effects tools.ProgramEffects) {
	s.mu.Lock()
	s.effects = append(s.effects, effects)
	hasObs := effects.Observation != nil
	s.mu.Unlock()
	if hasObs {
		select {
		case s.seen <- struct{}{}:
		default:
		}
	}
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
	sink := &recordingEffectSink{seen: make(chan struct{}, 1)}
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

	// The detached job waits on our native tail gate until AFTER the foreground
	// call has returned and settled its window, then launches an external process.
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
	// Release the detached job AFTER foreground evaluation ended.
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
