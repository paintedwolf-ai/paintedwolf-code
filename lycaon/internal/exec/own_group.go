package exec

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sync"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/osprocess"
)

// ProcessGroup retains the executor's actual supervisor, native Wait, and tree
// guard for an asynchronous caller. Stop cannot signal a settled invocation.
type ProcessGroup struct {
	command  *exec.Cmd
	guard    runGuard
	record   func(osprocess.Incarnation) error
	cleanup  func()
	waitOnce sync.Once
	done     chan struct{}
	mu       sync.Mutex
	settled  bool
	waitErr  error
}

// StartInOwnGroup registers a prepared invocation's existing tree owner before
// the helper releases payload execution. The caller retains its input cleanup.
func StartInOwnGroup(ctx context.Context, cmd *exec.Cmd) (*ProcessGroup, error) {
	state, err := claimPrepared(cmd)
	if err != nil {
		return nil, err
	}
	group, err := prepareProcessGroup(cmd)
	if err != nil {
		return nil, err
	}
	group.record = state.record
	if err := confine.ValidateProcessInputs(ctx, group.command); err != nil {
		return nil, group.release(err)
	}
	if err := group.start(); err != nil {
		return nil, err
	}
	if err := confine.ConfirmProcessLaunch(ctx, group.command); err != nil {
		return nil, group.abort(err)
	}
	return group, nil
}

func prepareProcessGroup(cmd *exec.Cmd) (*ProcessGroup, error) {
	cmd, cleanup, err := superviseCommand(cmd, func() {}, ProcessPriorityNormal)
	if err != nil {
		return nil, err
	}
	return guardProcessGroup(cmd, cleanup)
}

// StartHostGroup starts a program of the host's own tools in a group that ends
// every program it leaves behind. cmd runs as it is, without a supervisor, so that
// the caller can measure exactly its processes.
func StartHostGroup(cmd *exec.Cmd) (*ProcessGroup, error) {
	group, err := guardProcessGroup(cmd, func() {})
	if err != nil {
		return nil, err
	}
	if err := group.start(); err != nil {
		return nil, err
	}
	return group, nil
}

func guardProcessGroup(cmd *exec.Cmd, cleanup func()) (*ProcessGroup, error) {
	guard, err := newRunGuard(ProcessPriorityNormal)
	if err != nil {
		cleanup()
		return nil, err
	}
	guard.configure(cmd)
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = PipelineWaitDelay
	}
	return &ProcessGroup{command: cmd, guard: guard, cleanup: cleanup, done: make(chan struct{})}, nil
}

func (g *ProcessGroup) release(err error) error {
	err = errors.Join(err, g.guard.release())
	g.cleanup()
	return err
}

func (g *ProcessGroup) abort(err error) error {
	g.guard.kill(g.command)
	_ = g.guard.wait(g.command)
	return g.release(fmt.Errorf("process group: %w", err))
}

func (g *ProcessGroup) start() error {
	if err := g.command.Start(); err != nil {
		return g.release(err)
	}
	if err := g.guard.onStarted(g.command, g.record); err != nil {
		return g.abort(err)
	}
	return nil
}

// The confinement availability probe already carries its fixed profile inputs;
// it has no native invocation binding to claim or release.
func runHelperProbeGroup(cmd *exec.Cmd) error {
	group, err := prepareProcessGroup(cmd)
	if err != nil {
		return err
	}
	if err := group.start(); err != nil {
		return err
	}
	return group.Wait()
}

// Wait settles native exit and tree cleanup once, including concurrent callers.
func (g *ProcessGroup) Wait() error {
	g.waitOnce.Do(func() {
		g.waitErr = g.guard.wait(g.command)
		g.mu.Lock()
		g.settled = true
		g.guard.kill(g.command)
		if left := g.guard.release(); left != nil {
			g.waitErr = errors.Join(g.waitErr, left)
		}
		g.cleanup()
		g.mu.Unlock()
		close(g.done)
	})
	<-g.done
	return g.waitErr
}

// Stop terminates this live group through its existing guard; Wait still owns
// native settlement and release. It never touches a later reused process group.
func (g *ProcessGroup) Stop() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.settled {
		g.guard.kill(g.command)
	}
}

// RunInOwnGroup settles the same owned lifecycle for synchronous producers.
func RunInOwnGroup(ctx context.Context, cmd *exec.Cmd) error {
	group, err := StartInOwnGroup(ctx, cmd)
	if err != nil {
		return err
	}
	return group.Wait()
}
