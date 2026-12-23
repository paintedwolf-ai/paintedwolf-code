package hostprocess

import (
	"cmp"
	"context"
	"maps"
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

// Capture is one observation of the host's processes and listening sockets, so
// a process and its socket are always read together.
type Capture struct {
	At        time.Time
	Processes []CapturedProcess
	Listeners []PortHolder
	// Unread counts live processes the host refused to describe.
	Unread int
	// ListenersComplete is false when the host withheld sockets.
	ListenersComplete bool
}

// CaptureHost observes this host for a session.
func CaptureHost(ctx context.Context, session string) (Capture, error) {
	return New().Capture(ctx, session)
}

// Capture observes the host for a session. Callers decide what the caller's
// approval lets them show.
func (s *Service) Capture(ctx context.Context, session string) (Capture, error) {
	at := time.Now().UTC()
	table, err := s.listeners(lineage.ListenerQuery{})
	if err != nil {
		return Capture{}, err
	}
	pids, err := s.list()
	if err != nil {
		return Capture{}, err
	}
	seen, err := s.attribute(ctx, session, pids)
	if err != nil {
		return Capture{}, err
	}
	return Capture{At: at, Processes: seen.sorted(), Listeners: seen.holders(table), Unread: seen.unread, ListenersComplete: table.Complete}, nil
}

// observed is a set of processes read in one pass, with their descent.
type observed struct {
	processes map[int]*CapturedProcess
	// unread counts live processes that could not be described.
	unread int
}

// attribute reads the processes at pids and says which the session started. A
// process is the session's own only when the same process stood before and
// after the walk that found it among the session's descendants: the walk names
// a number, which the host can reuse.
func (s *Service) attribute(ctx context.Context, session string, pids []int) (observed, error) {
	seen := observed{processes: make(map[int]*CapturedProcess, len(pids))}
	for _, pid := range pids {
		if err := ctx.Err(); err != nil {
			return observed{}, err
		}
		if pid <= 0 {
			continue
		}
		process, err := s.inspect(pid)
		switch {
		case err == nil:
			seen.processes[pid] = &CapturedProcess{Process: process}
		case ProcessExists(pid):
			seen.unread++
		}
	}
	launches, err := s.launches(session)
	if err != nil {
		return observed{}, err
	}
	for pid, launch := range launches {
		before := seen.processes[pid]
		if before == nil {
			continue
		}
		after, err := s.inspect(pid)
		if err != nil || !sameProcess(before.Process, after) {
			// The number changed hands around the walk, so its holder now is
			// live and its descent unknown.
			delete(seen.processes, pid)
			if err == nil {
				seen.unread++
			}
			continue
		}
		after.Owned = true
		seen.processes[pid] = &CapturedProcess{Process: after, Launch: launch}
	}
	return seen, nil
}

// sorted lists the processes in PID order.
func (o observed) sorted() []CapturedProcess {
	out := make([]CapturedProcess, 0, len(o.processes))
	for _, pid := range slices.Sorted(maps.Keys(o.processes)) {
		out = append(out, *o.processes[pid])
	}
	return out
}

// holders pairs each socket with the processes that held it when the table was
// read, ordered by port, protocol, address and PID. A holder that exited or
// whose number was reused since is unknown, never the process now there.
func (o observed) holders(table lineage.ListenerTable) []PortHolder {
	var out []PortHolder
	for _, listener := range table.Listeners {
		socket := ListeningSocket{Protocol: listener.Protocol, Address: listener.Addr.Addr().Unmap(), Port: int(listener.Addr.Port()), UID: listener.UID}
		known := false
		for _, holder := range listener.Holders {
			process := o.processes[holder.PID]
			if process == nil || holder.Started < 0 || process.StartOrder != uint64(holder.Started) {
				continue
			}
			known = true
			out = append(out, PortHolder{Socket: socket, Process: process})
		}
		if !known {
			out = append(out, PortHolder{Socket: socket})
		}
	}
	slices.SortStableFunc(out, func(a, b PortHolder) int {
		return cmp.Or(cmp.Compare(a.Socket.Port, b.Socket.Port), cmp.Compare(a.Socket.Protocol, b.Socket.Protocol),
			a.Socket.Address.Compare(b.Socket.Address), cmp.Compare(holderPID(a), holderPID(b)))
	})
	return out
}

func holderPID(h PortHolder) int {
	if h.Process == nil {
		return 0
	}
	return h.Process.PID
}

// sameProcess holds across an exec, which keeps the process and its descent but
// changes its instance on macOS.
func sameProcess(a, b Process) bool { return a.PID == b.PID && a.StartOrder == b.StartOrder }
