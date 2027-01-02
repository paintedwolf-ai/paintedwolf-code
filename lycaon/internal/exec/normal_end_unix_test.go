//go:build unix

package exec

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A command that ends by itself ends with the programs it left running, on every
// system and however it was started. They are asked first and may finish their
// work; one that does not is killed. The command keeps its own exit code.
func TestACommandThatEndsLeavesNoProgramRunning(t *testing.T) {
	t.Parallel()
	const code = 3
	starts := map[string]func(t *testing.T, stage Stage, opts ExecOpts) (int, error){
		"in the foreground": func(t *testing.T, stage Stage, opts ExecOpts) (int, error) {
			return pipelineOutcome(RunPipeline(t.Context(), []Stage{stage}, opts))
		},
		"before another stage": func(t *testing.T, stage Stage, opts ExecOpts) (int, error) {
			result, err := RunPipeline(t.Context(), []Stage{stage, {Name: "cat"}}, opts)
			if result == nil || len(result.Stages) == 0 {
				return -1, err
			}
			return result.Stages[0].ExitStatus(), err
		},
		"in the background": func(t *testing.T, stage Stage, opts ExecOpts) (int, error) {
			job, err := StartPipelineAsync(t.Context(), []Stage{stage}, opts, io.Discard, io.Discard)
			testutil.FailErr(t, "start", err)
			return pipelineOutcome(job.Wait())
		},
		"on a terminal": func(t *testing.T, stage Stage, opts ExecOpts) (int, error) {
			terminal, err := StartPTY(t.Context(), stage.Name, stage.Args, PTYOpts{Launch: opts.Launch, Dir: opts.Dir, NoTimeout: true})
			testutil.FailErr(t, "start", err)
			go func() { _, _ = io.Copy(io.Discard, terminal) }()
			waited := terminal.Wait()
			return exitCodeFromWait(waited), terminal.Close()
		},
		"as a process group": func(t *testing.T, stage Stage, opts ExecOpts) (int, error) {
			cmd, cleanup, err := PrepareCommand(context.WithoutCancel(t.Context()), stage.Name, stage.Args, opts)
			testutil.FailErr(t, "prepare", err)
			defer cleanup()
			var output bytes.Buffer
			cmd.Stdout = &output
			group, err := StartInOwnGroup(t.Context(), cmd)
			testutil.FailErr(t, "start", err)
			err = group.Wait()
			if errors.Is(err, ErrStopIncomplete) {
				return -1, err
			}
			return exitCodeFromWait(err), nil
		},
	}
	for name, start := range starts {
		for kind, program := range map[string]struct {
			onRequest string
			finishes  bool
		}{
			"finishes its work":   {`echo done > finished; exit 0`, true},
			"ignores the request": {"", false},
		} {
			t.Run(name+"/the program "+kind, func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				script := `sh -c 'trap "$0" TERM HUP; echo $$ > next && mv next program.pid; while :; do sleep 0.05; done' "$0" &
while [ ! -f program.pid ]; do sleep 0.01; done; exit 3`
				got, err := start(t, Stage{Name: "/bin/sh", Args: []string{"-c", script, program.onRequest}},
					ExecOpts{Launch: HostLaunch("exec test"), Dir: dir})
				pid := waitForPIDFile(t, filepath.Join(dir, "program.pid"))
				if osprocess.Alive(pid) {
					defer func() { _ = syscall.Kill(pid, syscall.SIGKILL) }()
					t.Errorf("program %d still runs after its command", pid)
				}
				if got != code || err != nil {
					t.Errorf("the command returned %d and %v, want %d", got, err, code)
				}
				if _, err := os.Stat(filepath.Join(dir, "finished")); (err == nil) != program.finishes {
					t.Errorf("looking for the program's work returned %v, want it done: %t", err, program.finishes)
				}
			})
		}
	}
}
