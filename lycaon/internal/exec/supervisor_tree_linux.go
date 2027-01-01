//go:build linux

package exec

import (
	"errors"
	"os"
	"syscall"
	"time"

	"github.com/lycaon/lycaon/internal/osprocess"
)

// errPrimaryRuns is the outcome of a command that is still running when its
// supervisor has to give up on it.
var errPrimaryRuns = errors.New("the command did not take the signals of its stop")

// treeOps end everything below this process, which adopts what its children
// leave behind. Tests let single operations fail.
var treeOps = defaultTreeOps

func defaultTreeOps() sessionOps {
	ops := platformOps().sessionOps
	ops.sessionMembers = osprocess.Descendants
	ops.childless = func() bool { return reapChildren(syscall.WNOHANG) }
	return ops
}

// reapChildren collects ended children, adopted ones too, and reports whether
// none is left. Without WNOHANG it waits until that is so.
func reapChildren(options int) bool {
	for {
		var status syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &status, options, nil)
		switch {
		case errors.Is(err, syscall.EINTR), err == nil && pid > 0:
		default:
			return errors.Is(err, syscall.ECHILD)
		}
	}
}

// supervision settles one primary command and every descendant of root.
type supervision struct {
	root, primary int
	// leaves says that the tree goes on once the primary has ended by itself.
	leaves   bool
	finished <-chan error
	events   <-chan os.Signal
	// gone closes when the engine that launched the command disappears.
	gone  <-chan struct{}
	grace time.Duration
	ops   sessionOps
}

// settle ends the tree once the primary finishes, unless that leaves it running, or
// once the engine asks, without further delay on a kill request. Engine loss starts
// the same grace as a stop. It returns the primary's outcome, the programs that the
// command had left running and that are ended now, and what it could not end.
// Without an engine nobody hears of that, so it returns only once everything has
// ended: until then the engine's companion sees the supervisor and keeps the
// directories that its programs may use.
func (s supervision) settle() (result error, ended osprocess.Ended, left error) {
	// The primary is known without a look at the process table.
	var known []osprocess.Incarnation
	if inc, ok := osprocess.IncarnationOf(s.primary); ok {
		known = append(known, inc)
	}
	collected, hard := false, false
	select {
	case result = <-s.finished:
		if s.leaves {
			return result, ended, nil
		}
		collected = true
	case sig := <-s.events:
		hard = sig == syscall.SIGUSR2
	case <-s.gone:
	}
	// Wait owns only the primary child; adopted children are reaped after it.
	childless := s.ops.childless
	s.ops.childless = func() bool {
		if !collected {
			select {
			case result = <-s.finished:
				collected = true
			default:
				return false
			}
		}
		return childless()
	}
	if s.leaves {
		members, _ := s.ops.sessionMembers(s.root) // whoever was listed is named
		ended, _ = osprocess.LeftBehind(s.primary, members)
	}
	end := s.ops.newSessionEnd(osprocess.Incarnation{PID: s.root}, true, known)
	if !collected && !hard {
		end.signalAll(known, syscall.SIGTERM)
	}
	grace := time.NewTimer(s.grace)
	defer grace.Stop()
	for !hard && end.finishing() {
		select {
		case sig := <-s.events:
			hard = sig == syscall.SIGUSR2
		case <-grace.C:
			hard = true
		case <-time.After(sessionEndPoll):
		}
	}
	left = end.run()
	select {
	case <-s.gone:
		if !collected {
			result = <-s.finished
		}
		reapChildren(0)
		return result, ended, nil
	default:
	}
	if collected {
		return result, ended, left
	}
	if len(known) > 0 && end.mayRun(known[0]) {
		return errPrimaryRuns, ended, left
	}
	return <-s.finished, ended, left
}
