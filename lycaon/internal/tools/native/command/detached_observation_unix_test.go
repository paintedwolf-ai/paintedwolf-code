//go:build unix

package command_test

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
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

	fifo, release := programReleaseGate(t, f.Dir)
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

	// The detached job waits on a native read of the FIFO until AFTER the
	// foreground call has returned and settled its window, then launches an
	// external process.
	src := fmt.Sprintf("head -n 1 %s && external -- /bin/sh -c true &", strconv.Quote(fifo))
	out, err := f.call(t, t.Context(), src)
	testutil.FailErr(t, "launch detached delayed external job", err)
	outcome := decodeOutcome(t, out)
	if outcome.State != "running" {
		t.Fatalf("call returned a settled program: %s", out)
	}

	// Release the detached job AFTER foreground evaluation ended.
	testutil.FailErr(t, "release detached job", release())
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
