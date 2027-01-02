//go:build linux

package exec

import (
	"errors"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/lycaon/lycaon/internal/exec/internal/procsignal"
	"github.com/lycaon/lycaon/internal/osprocess"
)

// Detached is a program that is meant to outlive the one that starts it. It has
// neither a supervisor nor a companion; until its starter lets go of it, Stop ends
// it together with its process group.
type Detached struct {
	cmd                   *exec.Cmd
	leader                osprocess.Incarnation
	grace                 time.Duration
	exited                chan error
	done                  chan struct{}
	stop                  sync.Once
	mu                    sync.Mutex
	stopping, reaped      bool
	observed, reapAllowed chan struct{}
	signalGroup           func(osprocess.Incarnation, syscall.Signal) error
}

// StartDetached starts cmd in a session of its own, out of reach of the terminal's
// signals. grace is how long Stop lets it exit before it kills the group.
func StartDetached(cmd *exec.Cmd, grace time.Duration) (*Detached, error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	leader, ok := platformOps().incarnationOf(cmd.Process.Pid)
	if !ok {
		// Stop could not signal it, but its process handle still reaches it.
		err := errors.New("the started program cannot be identified")
		if killErr := cmd.Process.Kill(); killErr != nil {
			return nil, errors.Join(err, killErr)
		}
		_ = cmd.Wait()
		return nil, err
	}
	started := &Detached{cmd: cmd, leader: leader, grace: grace, exited: make(chan error, 1), done: make(chan struct{}),
		observed: make(chan struct{}), reapAllowed: make(chan struct{}), signalGroup: procsignal.SignalGroup}
	go started.wait()
	return started, nil
}

// PID is the program's process ID, which is its session's too.
func (d *Detached) PID() int { return d.cmd.Process.Pid }

func (d *Detached) wait() {
	// Observe exit while leaving the leader unreaped. Its PID also pins the
	// session's group ID until Stop has finished any group-wide signaling.
	observed := osprocess.AwaitExit(d.cmd.Process.Pid)
	d.mu.Lock()
	close(d.observed)
	if d.stopping {
		d.mu.Unlock()
		<-d.reapAllowed
		d.mu.Lock()
	}
	if !observed {
		// A failed observer cannot leave Wait holding the ownership lock on a
		// still-running child. Process.Kill uses the owned process handle.
		_ = d.cmd.Process.Kill()
	}
	err := d.cmd.Wait()
	d.reaped = true
	d.mu.Unlock()
	switch {
	case !observed:
		err = errors.New("the program's exit could not be observed")
	case err == nil:
		err = errors.New("exit status 0")
	}
	d.exited <- err
	close(d.done)
}

// Exited reports how the program ended, if it ends.
func (d *Detached) Exited() <-chan error { return d.exited }

// Stop retains the unreaped leader until its final group signal has completed.
func (d *Detached) Stop() bool {
	stopped := false
	d.stop.Do(func() {
		d.mu.Lock()
		if d.reaped {
			d.mu.Unlock()
			<-d.done
			return
		}
		stopped = true
		d.stopping = true
		_ = d.signalGroup(d.leader, syscall.SIGTERM)
		d.mu.Unlock()
		select {
		case <-d.observed:
		case <-time.After(d.grace):
		}
		// The leader has not been reaped, even if TERM made it exit. Finish
		// owned descendants before permitting Wait to release its group ID.
		d.mu.Lock()
		_ = d.signalGroup(d.leader, syscall.SIGKILL)
		close(d.reapAllowed)
		d.mu.Unlock()
		<-d.done
	})
	return stopped
}
