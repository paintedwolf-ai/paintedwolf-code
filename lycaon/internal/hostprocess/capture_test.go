//go:build (darwin && cgo) || linux

package hostprocess

import (
	"maps"
	"net/netip"
	"os"
	"slices"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/lineage"
	"github.com/lycaon/lycaon/internal/testutil"
)

// hostFixture is a host whose processes the test replaces while a capture runs.
type hostFixture struct {
	running   map[int]Process
	listeners []lineage.Listener
	launches  map[int]lineage.ID
	// refuses holds live processes the host does not describe.
	refuses map[int]bool
	// parents are what the host tells about a process it does not describe.
	parents map[int]int
	// hidden holds processes whose descriptors the host keeps from the walk.
	hidden map[int]bool
	// helpers are the processes the launch named as the sandbox's own.
	helpers []lineage.ProcessIdentity
	// atWalk runs as the session's descendants are counted.
	atWalk func()
}

func (h *hostFixture) service() *Service {
	return &Service{
		listeners: func(lineage.ListenerQuery) (lineage.ListenerTable, error) {
			return lineage.ListenerTable{Listeners: h.listeners, Complete: true}, nil
		},
		list: func() ([]int, error) { return slices.Collect(maps.Keys(h.running)), nil },
		inspect: func(pid int) (Process, error) {
			process, ok := h.running[pid]
			if !ok || h.refuses[pid] {
				return Process{}, ErrStale
			}
			return process, nil
		},
		parent:  func(pid int) (int, bool) { parent, ok := h.parents[pid]; return parent, ok },
		hidden:  func(pid int) bool { return h.hidden[pid] },
		helpers: func(string) []lineage.ProcessIdentity { return h.helpers },
		launches: func(string) (map[int]lineage.ID, error) {
			found := maps.Clone(h.launches)
			if h.atWalk != nil {
				h.atWalk()
			}
			return found, nil
		},
	}
}

// No platform assigns PIDs this large, so nothing outside the fixture answers.
const fixturePID = 1 << 30

// A PID that passes to another process during the capture belongs to nobody,
// whichever side of the walk it changed on, and neither does its socket. An
// exec keeps the process, and its descent with it.
func TestCaptureOwnsAProcessOnlyAcrossTheWalk(t *testing.T) {
	first := Process{PID: fixturePID, StartOrder: 100, Instance: "7:1", Name: "server"}
	reused := Process{PID: fixturePID, StartOrder: 200, Instance: "9:1", Name: "server"}
	executed := Process{PID: fixturePID, StartOrder: 100, Instance: "7:2", Name: "worker"}
	socket := lineage.Listener{Protocol: lineage.ProtocolTCP, Addr: netip.MustParseAddrPort("127.0.0.1:4000")}
	for _, tc := range []struct {
		name   string
		after  Process
		owned  bool
		absent bool
	}{
		{"unchanged", first, true, false},
		{"reused", reused, false, true},
		{"executed", executed, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			held := socket
			held.Holders = []lineage.ProcessIdentity{{PID: fixturePID, Started: int64(first.StartOrder)}}
			host := &hostFixture{
				running: map[int]Process{fixturePID: first}, listeners: []lineage.Listener{held},
				launches: map[int]lineage.ID{fixturePID: "launch"},
			}
			host.atWalk = func() { host.running[fixturePID] = tc.after }
			got, err := host.service().Capture(t.Context(), "session")
			testutil.FailErr(t, "capture", err)
			if len(got.Listeners) != 1 {
				t.Fatalf("listeners = %+v", got.Listeners)
			}
			if tc.absent {
				if len(got.Processes) != 0 || got.Listeners[0].Process != nil || got.Unread != 1 || got.OwnUnread != 1 {
					t.Fatalf("a reused PID was attributed or left out unsaid: %+v held by %+v, %d unread", got.Processes, got.Listeners[0].Process, got.Unread)
				}
				return
			}
			want := tc.after
			want.Owned = tc.owned
			holder := got.Listeners[0].Process
			if len(got.Processes) != 1 || !sameCaptured(got.Processes[0], want, "launch") || holder == nil || !sameCaptured(*holder, want, "launch") {
				t.Fatalf("captured %+v holding %+v, want %+v", got.Processes, holder, want)
			}
		})
	}
}

// The session's own view is partial only where something of its own is missing,
// and the whole host's wherever the host held anything back.
func TestCaptureSaysWhoseProcessesAndSocketsAreMissing(t *testing.T) {
	live, parent, first := os.Getpid(), os.Getppid(), Process{PID: 1}
	// below is a host where shell is the session's and starts the others.
	const shell, elevated, below = fixturePID, fixturePID + 1, fixturePID + 2
	started := func(more ...Process) map[int]Process {
		running := map[int]Process{1: first, shell: {PID: shell, ParentPID: 1, StartOrder: 3}}
		for _, process := range more {
			running[process.PID] = process
		}
		return running
	}
	mine := map[int]lineage.ID{shell: "launch"}
	sandbox := []lineage.ProcessIdentity{{PID: elevated, Started: 7}, {PID: below, Started: 8}}
	type missing struct {
		unread, own                  int
		processes, listeners, ownSet bool
	}
	for _, tc := range []struct {
		name string
		host *hostFixture
		want missing
	}{
		{"everything described", &hostFixture{running: map[int]Process{1: first}}, missing{processes: true, listeners: true, ownSet: true}},
		{"the list leaves processes out", &hostFixture{running: map[int]Process{}}, missing{listeners: true, ownSet: true}},
		{"another program withheld", &hostFixture{running: map[int]Process{1: first, live: {PID: live}}, refuses: map[int]bool{live: true}},
			missing{unread: 1, processes: true, listeners: true, ownSet: true}},
		{"the session's program withheld", &hostFixture{running: map[int]Process{1: first, live: {PID: live}}, refuses: map[int]bool{live: true},
			launches: map[int]lineage.ID{live: "launch"}}, missing{unread: 1, own: 1, processes: true, listeners: true}},
		{"another user's programs below the session's", &hostFixture{launches: mine, hidden: map[int]bool{elevated: true, below: true},
			running: started(Process{PID: elevated, ParentPID: shell}, Process{PID: below, ParentPID: elevated})}, missing{own: 2, processes: true, listeners: true}},
		{"such a program the host does not describe", &hostFixture{launches: mine, hidden: map[int]bool{parent: true}, parents: map[int]int{parent: shell},
			refuses: map[int]bool{parent: true}, running: started(Process{PID: parent})}, missing{unread: 1, own: 1, processes: true, listeners: true}},
		{"such a program that ended", &hostFixture{launches: mine, hidden: map[int]bool{elevated: true},
			running: started(Process{PID: elevated, ParentPID: shell, Stats: ProcessStats{State: "Z"}})}, missing{processes: true, listeners: true, ownSet: true}},
		{"the sandbox's helpers beside a command", &hostFixture{launches: mine, hidden: map[int]bool{elevated: true, below: true}, helpers: sandbox,
			running: started(Process{PID: elevated, ParentPID: shell, StartOrder: 7}, Process{PID: below, ParentPID: elevated, StartOrder: 8})},
			missing{processes: true, listeners: true, ownSet: true}},
		{"a program that shut itself off below a helper", &hostFixture{launches: mine, hidden: map[int]bool{elevated: true, below: true}, helpers: sandbox[:1],
			running: started(Process{PID: elevated, ParentPID: shell, StartOrder: 7}, Process{PID: below, ParentPID: elevated, StartOrder: 8})},
			missing{own: 1, processes: true, listeners: true}},
		{"a hidden program with the number of an ended helper", &hostFixture{launches: mine, hidden: map[int]bool{elevated: true}, helpers: sandbox[:1],
			running: started(Process{PID: elevated, ParentPID: shell, StartOrder: 9})}, missing{own: 1, processes: true, listeners: true}},
		{"another user's program below another program", &hostFixture{launches: mine, hidden: map[int]bool{below: true},
			running: started(Process{PID: elevated, ParentPID: shell}, Process{PID: below, ParentPID: elevated})}, missing{processes: true, listeners: true, ownSet: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.host.service().Capture(t.Context(), "session")
			testutil.FailErr(t, "capture", err)
			if found := (missing{got.Unread, got.OwnUnread, got.ProcessesComplete, got.ListenersComplete, got.OwnListenersComplete}); found != tc.want {
				t.Fatalf("captured %+v, want %+v", found, tc.want)
			}
		})
	}
}

func TestCaptureNeedsPositiveStartTimes(t *testing.T) {
	for _, start := range []uint64{0, ^uint64(0)} {
		host := &hostFixture{
			running:  map[int]Process{fixturePID: {PID: fixturePID, StartOrder: start}},
			launches: map[int]lineage.ID{fixturePID: "launch"},
		}
		got, err := host.service().Capture(t.Context(), "session")
		testutil.FailErr(t, "capture", err)
		if len(got.Processes) != 0 || got.OwnUnread != 1 {
			t.Fatalf("start %d gave processes %+v, own unread %d", start, got.Processes, got.OwnUnread)
		}
	}
}

// The host's own reuse of a PID before the session's walk cannot lend the
// session a socket another process opened under that number.
func TestCaptureNeverPairsASocketWithALaterProcess(t *testing.T) {
	later := Process{PID: fixturePID, StartOrder: 200, Instance: "9:1"}
	host := &hostFixture{
		running: map[int]Process{fixturePID: later}, launches: map[int]lineage.ID{fixturePID: "launch"},
		listeners: []lineage.Listener{{
			Protocol: lineage.ProtocolTCP, Addr: netip.MustParseAddrPort("127.0.0.1:4000"),
			Holders: []lineage.ProcessIdentity{{PID: fixturePID, Started: 100}},
		}},
	}
	got, err := host.service().Capture(t.Context(), "session")
	testutil.FailErr(t, "capture", err)
	if len(got.Processes) != 1 || !got.Processes[0].Owned || len(got.Listeners) != 1 || got.Listeners[0].Process != nil {
		t.Fatalf("captured %+v holding %+v", got.Processes, got.Listeners)
	}
}

func sameCaptured(got CapturedProcess, want Process, launch lineage.ID) bool {
	return got.PID == want.PID && got.Instance == want.Instance && got.Owned == want.Owned && got.Launch == launch
}

// A real capture finds the session's process with its socket and launch, and
// an unrelated one with neither.
func TestCaptureReadsTheRunningHost(t *testing.T) {
	line, err := lineage.Open("command:call_1", "session")
	testutil.FailErr(t, "open lineage", err)
	t.Cleanup(func() { _ = line.Close() })
	owned, ownedPort := startHolder(t, line)
	foreign, foreignPort := startHolder(t, nil)
	got, err := CaptureHost(t.Context(), "session")
	testutil.FailErr(t, "capture", err)
	if !got.ProcessesComplete || got.OwnUnread != 0 || !got.OwnListenersComplete {
		t.Fatalf("capture is partial: %t, %d own unread, %t", got.ProcessesComplete, got.OwnUnread, got.OwnListenersComplete)
	}
	for _, tc := range []struct {
		pid, port int
		launch    lineage.ID
	}{{owned.Process.Pid, ownedPort, line.ID()}, {foreign.Process.Pid, foreignPort, ""}} {
		want, err := Observe(tc.pid)
		testutil.FailErr(t, "observe", err)
		want.Owned = tc.launch != ""
		i := slices.IndexFunc(got.Processes, func(p CapturedProcess) bool { return p.PID == tc.pid })
		if i < 0 || !sameCaptured(got.Processes[i], want, tc.launch) || !got.Processes[i].Stats.Available {
			t.Fatalf("process %d captured as %d of %d, want %+v", tc.pid, i, len(got.Processes), want)
		}
		j := slices.IndexFunc(got.Listeners, func(l PortHolder) bool {
			return l.Socket.Port == tc.port && l.Process != nil && l.Process.PID == tc.pid
		})
		if j < 0 || !sameCaptured(*got.Listeners[j].Process, want, tc.launch) {
			t.Fatalf("listener %d of process %d is missing", tc.port, tc.pid)
		}
	}
}

// A process's CPU time is what the kernel charged it, in real time units.
func TestCPUTimeMatchesTheKernelsCharge(t *testing.T) {
	charged := func() time.Duration {
		var usage unix.Rusage
		testutil.FailErr(t, "read resource usage", unix.Getrusage(unix.RUSAGE_SELF, &usage))
		return time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
	}
	// Linux counts in ticks of 10 ms for user and system time each.
	const rounding = 20 * time.Millisecond
	for charged() < 10*rounding {
	}
	before := charged()
	process, err := inspect(os.Getpid())
	testutil.FailErr(t, "inspect", err)
	if got, after := process.Stats.CPUTime, charged(); got < before-rounding || got > after+rounding {
		t.Fatalf("CPU time %s, charged between %s and %s", got, before, after)
	}
}
