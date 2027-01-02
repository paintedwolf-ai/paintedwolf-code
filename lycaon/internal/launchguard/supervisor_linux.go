//go:build linux

package launchguard

import (
	"errors"
	"net/netip"
	"os"
	"os/signal"
	"runtime"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/githelper/peerproc"
	"github.com/lycaon/lycaon/internal/launchbroker"
	"github.com/lycaon/lycaon/internal/lineage"
	"github.com/lycaon/lycaon/internal/workcount"
)

// maxConcurrentPeerQueries bounds simultaneous loopback peer inspections on
// the broker agent.
const maxConcurrentPeerQueries = 32

// maxConcurrentHelperVerifications bounds simultaneous Git helper peer
// verifications on the broker agent.
const maxConcurrentHelperVerifications = 32

// brokerAgent starts brokered programs and is their parent: one reaper
// collects them and reports each exit on its call channel.
type brokerAgent struct {
	mu                  sync.Mutex
	closing             bool
	calls               map[int]*brokerCall
	peerQueries         int
	helperVerifications int
	inspectPeerFn       func(local, remote netip.AddrPort, handles []uint64) (int, uint64, bool)
}

// serve answers the broker until every protected holder of the socket has
// closed it and every non-detached program it started has exited.
func (s *brokerAgent) serve(broker *os.File) {
	sigchld := make(chan os.Signal, 1)
	signal.Notify(sigchld, unix.SIGCHLD)
	defer signal.Stop(sigchld)
	done := make(chan struct{})
	go func() {
		s.serveBroker(broker)
		s.mu.Lock()
		s.closing = true
		s.mu.Unlock()
		close(done)
	}()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	tick := workcount.StartPeriodic("launchguard.brokerAgent.serve", 10*time.Millisecond)
	defer tick.Stop()
	for {
		reaped, noChildren := s.reapAvailable()
		if s.shouldExit(noChildren) {
			return
		}
		if reaped {
			continue
		}
		select {
		case <-sigchld:
		case <-done:
			done = nil
			_, noChildren := s.reapAvailable()
			if s.shouldExit(noChildren) {
				return
			}
		case <-ticker.C:
			tick.Wake()
		}
	}
}

func (s *brokerAgent) reapAvailable() (bool, bool) {
	reaped := false
	for {
		var wait unix.WaitStatus
		pid, err := unix.Wait4(-1, &wait, unix.WNOHANG, nil)
		switch {
		case errors.Is(err, unix.EINTR):
			continue
		case pid > 0:
			reaped = true
			s.finished(pid, wait)
		case errors.Is(err, unix.ECHILD):
			return reaped, true
		default:
			return reaped, false
		}
	}
}

func (s *brokerAgent) shouldExit(noChildren bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closing || s.peerQueries > 0 || s.helperVerifications > 0 {
		return false
	}
	if noChildren {
		return true
	}
	for _, call := range s.calls {
		if !call.detach {
			return false
		}
	}
	return true
}

// finished reports a brokered program's exit on its call channel.
func (s *brokerAgent) finished(pid int, wait unix.WaitStatus) bool {
	s.mu.Lock()
	call, ok := s.calls[pid]
	delete(s.calls, pid)
	if !ok {
		s.mu.Unlock()
		return false
	}
	event := launchbroker.Event{Exited: true}
	switch {
	case wait.Exited():
		event.Code = wait.ExitStatus()
	case wait.Signaled():
		event.Signal = int(wait.Signal())
	}
	abandoned := call.abandoned
	channel := call.channel
	if !abandoned {
		launchbroker.SendEvent(channel, event)
		// The channel's watcher owns the descriptor: shutting it down ends that
		// watch, which then closes it, so its number is never reused under it.
		_ = unix.Shutdown(channel, unix.SHUT_RDWR)
	}
	s.mu.Unlock()
	if abandoned {
		_ = unix.Close(channel)
	}
	return true
}

// serveBroker answers requests until every protected holder of the socket
// has closed it.
func (s *brokerAgent) serveBroker(broker *os.File) {
	defer func() { _ = broker.Close() }()
	defer runtime.KeepAlive(broker)
	payload := make([]byte, launchbroker.MaxRequest+1)
	control := make([]byte, launchbroker.ControlSpace())
	for {
		n, oobn, flags, _, err := unix.Recvmsg(int(broker.Fd()), payload, control, unix.MSG_CMSG_CLOEXEC)
		switch {
		case errors.Is(err, unix.EINTR):
			continue
		case err != nil || n == 0 && oobn == 0:
			return
		}
		if flags&(unix.MSG_TRUNC|unix.MSG_CTRUNC) != 0 || n > launchbroker.MaxRequest {
			for _, fd := range launchbroker.Rights(control[:oobn]) {
				_ = unix.Close(fd)
			}
			continue
		}
		request, fds, err := launchbroker.Decode(payload[:n], control[:oobn])
		if err != nil {
			continue
		}
		switch request.Kind {
		case launchbroker.KindExecutable:
			s.checkFile(fds[0], func() launchbroker.Event {
				ok := executableCandidate(request.Argv[0])
				return launchbroker.Event{Executable: &ok}
			})
		case launchbroker.KindInspectPeer:
			s.inspectPeer(request.PeerQuery, fds[0])
		case launchbroker.KindVerifyGitHelper:
			s.verifyGitHelper(request.GitHelperQuery, fds[0])
		default:
			s.start(request, fds)
		}
	}
}

func (s *brokerAgent) inspectPeer(query *launchbroker.PeerQuery, channel int) {
	if query == nil {
		launchbroker.SendEvent(channel, launchbroker.Event{Error: "missing peer query"})
		_ = unix.Close(channel)
		return
	}
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		launchbroker.SendEvent(channel, launchbroker.Event{Error: "broker is closing"})
		_ = unix.Close(channel)
		return
	}
	if s.peerQueries >= maxConcurrentPeerQueries {
		s.mu.Unlock()
		launchbroker.SendEvent(channel, launchbroker.Event{Error: "broker peer inspection limit reached"})
		_ = unix.Close(channel)
		return
	}
	s.peerQueries++
	s.mu.Unlock()

	go func() {
		defer func() {
			_ = unix.Close(channel)
			s.mu.Lock()
			s.peerQueries--
			s.mu.Unlock()
		}()
		local, remote, err := query.Endpoints()
		if err != nil {
			launchbroker.SendEvent(channel, launchbroker.Event{Error: err.Error()})
			return
		}
		inspect := s.inspectPeerFn
		if inspect == nil {
			inspect = lineage.InspectLoopbackPeer
		}
		pid, handle, matched := inspect(local, remote, query.Handles)
		launchbroker.SendEvent(channel, launchbroker.Event{
			Peer: &launchbroker.PeerMatch{
				Matched: matched,
				PID:     pid,
				Handle:  handle,
			},
		})
	}()
}

func (s *brokerAgent) verifyGitHelper(query *launchbroker.GitHelperQuery, channel int) {
	if query == nil {
		launchbroker.SendEvent(channel, launchbroker.Event{Error: "missing git helper query"})
		_ = unix.Close(channel)
		return
	}
	s.checkFile(channel, func() launchbroker.Event {
		err := peerproc.Verify(query.PeerPID, query.ServedPID, query.ServedStart, query.HelperPath, query.GitBinary)
		return launchbroker.Event{GitHelper: &launchbroker.GitHelperMatch{Verified: err == nil}}
	})
}

// A lookup on an unresponsive filesystem must not block other launches.
func (s *brokerAgent) checkFile(channel int, check func() launchbroker.Event) {
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		launchbroker.SendEvent(channel, launchbroker.Event{Error: "broker is closing"})
		_ = unix.Close(channel)
		return
	}
	if s.helperVerifications >= maxConcurrentHelperVerifications {
		s.mu.Unlock()
		launchbroker.SendEvent(channel, launchbroker.Event{Error: "broker file verification limit reached"})
		_ = unix.Close(channel)
		return
	}
	s.helperVerifications++
	s.mu.Unlock()

	go func() {
		defer func() {
			_ = unix.Close(channel)
			s.mu.Lock()
			s.helperVerifications--
			s.mu.Unlock()
		}()
		launchbroker.SendEvent(channel, check())
	}()
}

func (s *brokerAgent) start(request launchbroker.Request, fds []int) {
	channel := fds[0]
	defer func() {
		for _, fd := range fds[1:] {
			_ = unix.Close(fd)
		}
	}()
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		launchbroker.SendEvent(channel, launchbroker.Event{Error: "broker is closing"})
		_ = unix.Close(channel)
		return
	}
	if len(s.calls) >= maxConcurrentBrokerCalls {
		s.mu.Unlock()
		launchbroker.SendEvent(channel, launchbroker.Event{Error: "broker active call limit reached"})
		_ = unix.Close(channel)
		return
	}
	pid, err := startBrokered(request, fds)
	if err == nil {
		s.calls[pid] = &brokerCall{channel: channel, pid: pid, detach: request.Detach}
		// Send Started under s.mu before finished can observe s.calls[pid] and
		// emit Exited, guaranteeing Started -> Exited ordering on the channel.
		launchbroker.SendEvent(channel, launchbroker.Event{Started: pid})
	}
	s.mu.Unlock()
	if err != nil {
		event := launchbroker.Event{Error: err.Error()}
		if errors.Is(err, errProgramNotFound) {
			event.ErrorCode = launchbroker.ErrorCodeNotFound
		}
		launchbroker.SendEvent(channel, event)
		_ = unix.Close(channel)
		return
	}
	go s.endWhenAbandoned(channel, pid)
}

// endWhenAbandoned ends a non-detached brokered program's session when its
// caller closes the call channel before the program exited.
func (s *brokerAgent) endWhenAbandoned(channel, pid int) {
	buf := make([]byte, 1)
	for {
		n, err := unix.Read(channel, buf)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if n == 0 || err != nil {
			break
		}
	}
	s.mu.Lock()
	call, running := s.calls[pid]
	if running {
		if call.detach {
			delete(s.calls, pid)
			running = false
		} else {
			// The program leads its own session and group; the reaper collects
			// it and then closes the abandoned channel.
			call.abandoned = true
			_ = unix.Kill(-pid, unix.SIGKILL)
		}
	}
	s.mu.Unlock()
	if !running {
		_ = unix.Close(channel)
	}
}
