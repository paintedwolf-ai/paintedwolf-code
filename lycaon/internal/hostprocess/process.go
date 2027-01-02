// Package hostprocess owns host process snapshots and instance-bound signaling.
package hostprocess

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/lineage"
)

var ErrStale = errors.New("the process is no longer the one that was observed")
var ErrUnsupported = errors.New("instance-bound process operations are unavailable")

// ErrNotOwned reports a process that no launch of the session started. Approval
// cannot change it: the session's process authority is its own descendants.
var ErrNotOwned = errors.New("process was not started by this session")

// Process omits arguments and environment to avoid exposing secrets.
type Process struct {
	PID        int    `json:"pid"`
	ParentPID  int    `json:"parent_pid"`
	UID        uint32 `json:"uid"`
	Name       string `json:"name"`
	Executable string `json:"executable,omitempty"`
	Instance   string `json:"instance"`
	// Owned reports descent from a launch this session made. Only an owned
	// process can be signaled.
	Owned      bool         `json:"owned"`
	StartOrder uint64       `json:"-"`
	Stats      ProcessStats `json:"-"`
}

// ProcessStats holds observed kernel counters for the read-only ps view.
// Individual fields remain empty when that kernel observation was unavailable.
type ProcessStats struct {
	CPUTime       time.Duration
	Started       time.Time
	VirtualBytes  uint64
	ResidentBytes uint64
	TTY           string
	State         string
	Available     bool
}

// VisibleProcess is a read-only process observation for shell ps and pgrep.
type VisibleProcess struct {
	Process
	Command string
}

// Observe reads the kernel identity of a live process. Callers must retain the
// instance, rather than treating a PID alone as ownership evidence.
func Observe(pid int) (Process, error) { return inspect(pid) }

// IsCurrent compares an observation with the current kernel instance.
func IsCurrent(process Process) bool {
	current, err := inspect(process.PID)
	return err == nil && sameInstance(current, process)
}

// VisibleProcesses lists processes visible to the current user in PID order,
// with their command lines and whether the session started them.
func VisibleProcesses(ctx context.Context, session string) ([]VisibleProcess, error) {
	s := New()
	pids, err := s.list()
	if err != nil {
		return nil, err
	}
	seen, err := s.attribute(ctx, session, pids)
	if err != nil {
		return nil, err
	}
	out := make([]VisibleProcess, 0, len(seen.processes))
	for _, p := range seen.sorted() {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		command := strings.TrimSpace(readCommandLine(p.PID))
		// The command line is this process's only if the number did not change hands.
		if current, err := s.inspect(p.PID); err != nil || !sameInstance(p.Process, current) {
			continue
		}
		out = append(out, VisibleProcess{Process: p.Process, Command: cmp.Or(command, strings.TrimSpace(p.Executable), strings.TrimSpace(p.Name))})
	}
	return out, nil
}

// ProcessExists reports whether pid currently exists on the host.
func ProcessExists(pid int) bool {
	if pid <= 0 {
		return false
	}
	if _, err := inspect(pid); err == nil {
		return true
	}
	return processExistsFallback(pid)
}

// Service reads the host's processes and sockets and signals the session's own.
type Service struct {
	// listeners reads the host's listening sockets and their holders.
	listeners func(lineage.ListenerQuery) (lineage.ListenerTable, error)
	// launches is every process descended from the session's launches, with
	// the launch it descends from.
	launches func(session string) (map[int]lineage.ID, error)
	list     func() ([]int, error)
	inspect  func(pid int) (Process, error)
	// parent reads the parent of a process inspect cannot describe.
	parent func(pid int) (int, bool)
	// hidden reports a process whose descent the host keeps from the walk.
	hidden func(pid int) bool
	// helpers are the sandbox's own processes beside the session's programs.
	helpers func(session string) []lineage.ProcessIdentity
}

// New returns the service over this host.
func New() *Service {
	return &Service{listeners: lineage.Listeners, launches: lineage.SessionLaunches, list: listPIDs, inspect: inspect, parent: parentOf, hidden: lineage.DescentHidden, helpers: lineage.SessionHelpers}
}

func (s *Service) owns(session string, pid int) error {
	launches, err := s.launches(session)
	if err != nil {
		return err
	}
	if _, ok := launches[pid]; !ok {
		return ErrNotOwned
	}
	return nil
}

func sameInstance(a, b Process) bool {
	return a.PID == b.PID && a.Instance == b.Instance && a.UID == b.UID && a.Executable == b.Executable
}

// Signal signals a process descended from the session's own launches. It
// checks the instance and the descent again, then uses an atomic
// instance-targeted kernel call.
func (s *Service) Signal(ctx context.Context, session string, process Process, signal string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	current, err := s.inspect(process.PID)
	if err != nil {
		return err
	}
	if !sameInstance(current, process) {
		return ErrStale
	}
	if err := s.owns(session, process.PID); err != nil {
		return err
	}
	kind, err := parseSignal(signal)
	if err != nil {
		return err
	}
	return signalInstance(process, kind)
}
