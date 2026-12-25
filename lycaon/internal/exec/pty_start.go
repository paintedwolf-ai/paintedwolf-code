package exec

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/confine"
)

// StartPTY starts a caller-managed pseudo-terminal subprocess.
func StartPTY(ctx context.Context, name string, args []string, opts PTYOpts) (PTY, error) {
	if err := opts.Launch.validate(); err != nil {
		return nil, err
	}
	if err := validatePTYCommand(name); err != nil {
		return nil, err
	}
	lease, err := pipelineLease(nil)
	if err != nil {
		return nil, err
	}
	owned := true
	defer func() {
		if owned {
			lease.Release()
		}
	}()
	size := normalizeWinSize(opts.WinSize)

	execOpts := opts.toExecOpts()
	guard, err := newRunGuard(execOpts.ProcessPriority)
	if err != nil {
		return nil, err
	}

	main, terminal, err := openPTY(size)
	if err != nil {
		guard.release()
		return nil, err
	}
	// The program holds the terminal itself once it has started.
	defer func() { _ = terminal.Close() }()

	cmd, cleanup, err := prepareNativeCommand(ctx, name, args, execOpts, nil, terminal.Name())
	if err != nil {
		_ = main.Close()
		guard.release()
		return nil, err
	}
	cmd, cleanup, err = superviseCommand(cmd, cleanup, execOpts.ProcessPriority)
	if err != nil {
		_ = main.Close()
		guard.release()
		return nil, err
	}
	if err := confine.ValidateProcessInputs(ctx, cmd); err != nil {
		_ = main.Close()
		cleanup()
		guard.release()
		return nil, err
	}

	// The controlling terminal also creates the child process group.
	if err := startOnTerminal(cmd, terminal); err != nil {
		_ = main.Close()
		cleanup()
		guard.release()
		return nil, err
	}
	err = guard.onStarted(cmd)
	if record := opts.Launch.startRecorder(opts.Dir); err == nil && record != nil {
		err = record(cmd.Process.Pid)
	}
	if err == nil {
		err = opts.Launch.confirmStage(ctx, cmd, 0)
	}
	if err != nil {
		_ = main.Close()
		guard.kill(cmd)
		// Reap the child after guard setup fails.
		_ = guard.wait(cmd)
		cleanup()
		guard.release()
		return nil, fmt.Errorf("pty guard onStarted: %w", err)
	}

	owned = false
	return &ptySession{
		main:        main,
		cmd:         cmd,
		guard:       guard,
		cleanup:     func() { cleanup(); lease.Release() },
		confinement: opts.Launch.Confinement,
	}, nil
}
