package hostprocess

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/lycaon/lycaon/internal/lineage"
)

// CapturedProcess is a process with the session launch it descends from.
type CapturedProcess struct {
	Process
	// Launch is empty for a process the session did not start.
	Launch lineage.ID
}

// CapturedListener is one listening socket and one process holding it.
type CapturedListener struct {
	Socket ListeningSocket
	// Holder is nil when the host could not name the process.
	Holder *CapturedProcess
}

// Capture is one observation of the host's processes and listening sockets, so
// a process and its socket are always read together.
type Capture struct {
	At        time.Time
	Processes []CapturedProcess
	Listeners []CapturedListener
	// Unread counts live processes the host refused to describe.
	Unread int
	// ListenersComplete is false when the host withheld sockets.
	ListenersComplete bool
}

// CaptureHost observes this host for a session.
func CaptureHost(ctx context.Context, session string) (Capture, error) {
	return (&Service{listeners: lineage.Listeners, launches: lineage.SessionLaunches, list: listPIDs, inspect: inspect}).Capture(ctx, session)
}

// Capture observes the host for a session. A process is the session's own only
// when the same process stood before and after the walk that found it among the
// session's descendants: the walk names a number, which the host can reuse.
// Callers decide what the caller's approval lets them show.
func (s *Service) Capture(ctx context.Context, session string) (Capture, error) {
	capture := Capture{At: time.Now().UTC()}
	table, err := s.listeners(lineage.ListenerQuery{})
	if err != nil {
		return Capture{}, err
	}
	capture.ListenersComplete = table.Complete
	pids, err := s.list()
	if err != nil {
		return Capture{}, err
	}
	observed := make(map[int]*CapturedProcess, len(pids))
	for _, pid := range pids {
		if err := ctx.Err(); err != nil {
			return Capture{}, err
		}
		if pid <= 0 {
			continue
		}
		process, err := s.inspect(pid)
		switch {
		case err == nil:
			observed[pid] = &CapturedProcess{Process: process}
		case ProcessExists(pid):
			capture.Unread++
		}
	}
	launches, err := s.launches(session)
	if err != nil {
		return Capture{}, err
	}
	for pid, launch := range launches {
		before := observed[pid]
		if before == nil {
			continue
		}
		after, err := s.inspect(pid)
		if err != nil || !sameProcess(before.Process, after) {
			// The number changed hands around the walk, so its holder now is
			// live and its descent unknown.
			delete(observed, pid)
			if err == nil {
				capture.Unread++
			}
			continue
		}
		after.Owned = true
		observed[pid] = &CapturedProcess{Process: after, Launch: launch}
	}
	for _, process := range observed {
		capture.Processes = append(capture.Processes, *process)
	}
	slices.SortFunc(capture.Processes, func(a, b CapturedProcess) int { return cmp.Compare(a.PID, b.PID) })
	for _, listener := range table.Listeners {
		capture.Listeners = append(capture.Listeners, held(listener, observed)...)
	}
	slices.SortStableFunc(capture.Listeners, func(a, b CapturedListener) int {
		return cmp.Or(cmp.Compare(a.Socket.Port, b.Socket.Port), cmp.Compare(a.Socket.Protocol, b.Socket.Protocol),
			a.Socket.Address.Compare(b.Socket.Address))
	})
	return capture, nil
}

// held pairs a socket with each captured process that holds it.
func held(listener lineage.Listener, observed map[int]*CapturedProcess) []CapturedListener {
	socket := ListeningSocket{Protocol: listener.Protocol, Address: listener.Addr.Addr().Unmap(), Port: int(listener.Addr.Port()), UID: listener.UID}
	var out []CapturedListener
	for _, holder := range listener.Holders {
		process := observed[holder.PID]
		if process == nil || holder.Started < 0 || process.StartOrder != uint64(holder.Started) {
			continue
		}
		out = append(out, CapturedListener{Socket: socket, Holder: process})
	}
	if out == nil {
		out = []CapturedListener{{Socket: socket}}
	}
	slices.SortFunc(out, func(a, b CapturedListener) int {
		if a.Holder == nil || b.Holder == nil {
			return 0
		}
		return cmp.Compare(a.Holder.PID, b.Holder.PID)
	})
	return out
}

// sameProcess holds across an exec, which keeps the process and its descent but
// changes its instance on macOS.
func sameProcess(a, b Process) bool { return a.PID == b.PID && a.StartOrder == b.StartOrder }
