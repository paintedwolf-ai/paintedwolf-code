package exec

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/exec/internal/procsignal"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
)

// The child announces itself after installing its signal disposition. Cancel
// while the supervisor still owes it the entire grace period.
type cancelOnChild struct {
	cancel context.CancelFunc
	line   bytes.Buffer
	child  osprocess.Incarnation
}

func (w *cancelOnChild) Write(p []byte) (int, error) {
	n, err := w.line.Write(p)
	if line, _, ready := bytes.Cut(w.line.Bytes(), []byte("\n")); ready && w.child.PID == 0 {
		pid, _ := strconv.Atoi(string(line))
		w.child, _ = osprocess.IncarnationOf(pid)
		w.cancel()
	}
	return n, err
}

// Draining output can never decide when to kill the supervisor. A primary
// that exits on request keeps its own status while the child needs escalation.
func TestDrainBudgetStartsAfterSupervisorExit(t *testing.T) {
	t.Parallel()
	const script = `trap 'echo done > finished; exit 23' TERM
sh -c 'trap "" TERM; echo $$; exec sleep 15' &
wait`
	const drain = 20 * time.Millisecond
	for _, way := range []string{"pipeline", "group"} {
		t.Run(way, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			output := &cancelOnChild{cancel: cancel}
			opts := ExecOpts{Launch: HostLaunch("drain test"), Dir: t.TempDir(), Stdout: output}
			stage := Stage{Name: "/bin/bash", Args: []string{"-c", script}}
			var code int
			var err error
			switch way {
			case "pipeline":
				code, err = pipelineOutcome(runPipeline(ctx, []Stage{stage}, opts, drain))
			case "group":
				cmd, cleanup, prepareErr := PrepareCommand(ctx, stage.Name, stage.Args, opts)
				testutil.FailErr(t, "prepare", prepareErr)
				defer cleanup()
				cmd.Stdout, cmd.WaitDelay = output, drain
				group, startErr := StartInOwnGroup(ctx, cmd)
				testutil.FailErr(t, "start", startErr)
				err = group.Wait()
				code = exitCodeFromWait(err)
			}
			if output.child.PID == 0 {
				t.Fatalf("missing child identity from %q, command returned %v", output.line.String(), err)
			}
			if !output.child.Ended() {
				_ = procsignal.Signal(output.child, syscall.SIGKILL)
				t.Errorf("supervisor left child %d running", output.child.PID)
			}
			_, statErr := os.Stat(filepath.Join(opts.Dir, "finished"))
			testutil.FailErr(t, "primary acknowledged TERM", statErr)
			if code != 23 || errors.Is(err, ErrStopIncomplete) {
				t.Fatalf("command returned %d, %v, want the primary's exit 23 and a complete stop", code, err)
			}
		})
	}
}
