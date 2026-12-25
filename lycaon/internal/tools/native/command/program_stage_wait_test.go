package command_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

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
