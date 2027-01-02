package hostprocess

import (
	"cmp"
	"context"
	"maps"
	"math"
	"os"
	"slices"
	"time"

	"github.com/lycaon/lycaon/internal/lineage"
	"github.com/lycaon/lycaon/internal/osprocess"
)

// CapturedProcess is a process with the session launch it descends from.
type CapturedProcess struct {
	Process
	// Launch is empty for a process the session did not start.
	Launch lineage.ID
	// DescentUnknown marks a process the session may have started: the host
	// keeps from the walk what would say so.
	DescentUnknown bool
}

// Capture is one observation of the host's processes and listening sockets, so
// a process and its socket are always read together.
type Capture struct {
	At        time.Time
	Processes []CapturedProcess
	Listeners []PortHolder
	// Unread counts live processes the host refused to describe. OwnUnread
	// counts those the session may have started, described or not.
	Unread, OwnUnread int
	// ProcessesComplete is false when the host left processes out of its list.
	ProcessesComplete bool
	// ListenersComplete is false when the host withheld sockets, and
	// OwnListenersComplete when a process the session may have started can hold one.
	ListenersComplete, OwnListenersComplete bool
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
	s.addHidden(&seen, session, pids)
	return Capture{
		At: at, Processes: seen.sorted(), Listeners: seen.holders(table), Unread: seen.unread, OwnUnread: len(seen.undecided),
		// The first process always runs, so a list without it is a partial one.
		ProcessesComplete:    slices.Contains(pids, 1),
		ListenersComplete:    table.Complete,
		OwnListenersComplete: len(seen.undecided) == 0,
	}, nil
}

// observed is a set of processes read in one pass, with their descent.
type observed struct {
	processes map[int]*CapturedProcess
	// unread counts live processes that could not be described.
	unread int
	// undecided are live processes the session may have started.
	undecided map[int]bool
}

// attribute reads the processes at pids and says which the session started. A
// process is the session's own only when the same process stood before and
// after the walk that found it among the session's descendants: the walk names
// a number, which the host can reuse.
func (s *Service) attribute(ctx context.Context, session string, pids []int) (observed, error) {
	seen := observed{processes: make(map[int]*CapturedProcess, len(pids)), undecided: map[int]bool{}}
	refused := map[int]bool{}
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
			refused[pid] = true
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
			if refused[pid] {
				seen.undecided[pid] = true
			}
			continue
		}
		after, err := s.inspect(pid)
		if err != nil || !before.matches(after.incarnation()) {
			// The number changed hands around the walk, so its holder now is
			// live and its descent unknown.
			delete(seen.processes, pid)
			if err == nil || ProcessExists(pid) {
				seen.unread++
				seen.undecided[pid] = true
			}
			continue
		}
		after.Owned = true
		seen.processes[pid] = &CapturedProcess{Process: after, Launch: launch}
	}
	return seen, nil
}

// addHidden finds the processes whose descent the host hides from the walk,
// such as one started through sudo, and whose parents lead to the session. The
// sandbox's own processes are such ones too, but known from their launch.
func (s *Service) addHidden(seen *observed, session string, pids []int) {
	helpers := map[osprocess.Incarnation]bool{}
	for _, helper := range s.helpers(session) {
		if helper.Started > 0 {
			helpers[osprocess.Incarnation{PID: helper.PID, Start: helper.Started}] = true
		}
	}
	hidden := map[int]bool{}
	isHidden := func(pid int) bool {
		if _, asked := hidden[pid]; !asked {
			hidden[pid] = s.hidden(pid)
		}
		return hidden[pid]
	}
	parent := func(pid int) (int, bool) {
		if process := seen.processes[pid]; process != nil {
			return process.ParentPID, true
		}
		return s.parent(pid)
	}
	// Parents on the way are hidden too: a readable one that is not the
	// session's shows that nothing below it is.
	fromSession := func(pid int) bool {
		for range len(pids) {
			next, ok := parent(pid)
			if !ok || next <= 1 {
				return false
			}
			if process := seen.processes[next]; next == os.Getpid() || process != nil && process.Owned {
				return true
			}
			if !isHidden(next) {
				return false
			}
			pid = next
		}
		return false
	}
	for _, pid := range pids {
		process := seen.processes[pid]
		// A process that ended holds nothing, and Linux refuses its descriptors.
		if process != nil && (process.Owned || process.Stats.State == "Z") || seen.undecided[pid] || pid == os.Getpid() {
			continue
		}
		if process != nil && helpers[process.incarnation()] {
			continue
		}
		if !fromSession(pid) || !isHidden(pid) {
			continue
		}
		seen.undecided[pid] = true
		if process != nil {
			process.DescentUnknown = true
		}
	}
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
	for i, listener := range table.Listeners {
		socket := ListeningSocket{
			Protocol: listener.Protocol,
			Address:  listener.Addr.Addr().Unmap(),
			Port:     int(listener.Addr.Port()),
			UID:      listener.UID,
			IPv6Only: listener.IPv6Only,
		}
		socketHandle := listener.Handle
		if socketHandle == 0 {
			socketHandle = ^uint64(i)
		}
		known := false
		for _, holder := range listener.Holders {
			process := o.processes[holder.PID]
			if process == nil || !process.matches(osprocess.Incarnation{PID: holder.PID, Start: holder.Started}) {
				continue
			}
			known = true
			out = append(out, PortHolder{Socket: socket, Process: process, SocketHandle: socketHandle})
		}
		if !known {
			out = append(out, PortHolder{Socket: socket, SocketHandle: socketHandle})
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

// An exec changes the program instance on macOS but keeps its descent.
func (p Process) incarnation() osprocess.Incarnation {
	if p.StartOrder > math.MaxInt64 {
		return osprocess.Incarnation{}
	}
	return osprocess.Incarnation{PID: p.PID, Start: int64(p.StartOrder)}
}

func (p Process) matches(id osprocess.Incarnation) bool {
	return id.PID > 0 && id.Start > 0 && p.incarnation() == id
}
