//go:build unix

package exec

import (
	"bytes"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/osprocess"
)

// A program whose arguments name one of these makes the stop of its command
// fail in that way, in whatever process the stop runs.
const (
	stopRefused  = "stop-is-refused"
	stopIgnored  = "stop-is-ignored"
	stopUnlisted = "stop-finds-no-table"
)

// nobodyIdentified makes every look for a process's identity fail. A new program
// shows its arguments only once it is loaded, too late to choose it by them.
var nobodyIdentified atomic.Bool

// Every end in this test binary runs on these operations, the re-executed
// supervisor and companion included.
var _ = instrumentPlatform()

func instrumentPlatform() bool {
	platformOps = func() guardOps {
		ops := defaultGuardOps()
		awaitExit, members, signal := ops.awaitExit, ops.sessionMembers, ops.signalProcess
		ops.awaitExit = func(pid int) bool {
			observed := awaitExit(pid)
			// The guard settles a sandboxed launch by this state right after. On
			// cancellation cmd.Wait can collect the process before the look.
			if observed && !osprocess.Exited(pid) && syscall.Kill(pid, 0) == nil {
				panic(fmt.Sprintf("process %d was reported exited while it still ran", pid))
			}
			return observed
		}
		ops.sessionMembers = failingTable(members)
		identify := ops.incarnationOf
		ops.incarnationOf = func(pid int) (osprocess.Incarnation, bool) {
			if nobodyIdentified.Load() {
				return osprocess.Incarnation{}, false
			}
			return identify(pid)
		}
		ops.signalProcess = func(inc osprocess.Incarnation, sig syscall.Signal) error {
			switch {
			case argumentsName(inc, stopRefused):
				return syscall.EPERM
			case argumentsName(inc, stopIgnored):
				return nil
			}
			return signal(inc, sig)
		}
		return ops
	}
	return true
}

// failingTable cannot list processes once one of them names stopUnlisted.
func failingTable(list func(int) ([]osprocess.Incarnation, error)) func(int) ([]osprocess.Incarnation, error) {
	return func(root int) ([]osprocess.Incarnation, error) {
		found, err := list(root)
		if slices.ContainsFunc(found, func(inc osprocess.Incarnation) bool { return argumentsName(inc, stopUnlisted) }) {
			return nil, syscall.EMFILE
		}
		return found, err
	}
}

func argumentsName(inc osprocess.Incarnation, way string) bool {
	return bytes.Contains(processArguments(inc.PID), []byte(way))
}

// processesNaming returns the processes that have text in their arguments.
func processesNaming(t testing.TB, text string) []int {
	t.Helper()
	table, err := exec.Command("ps", "-axww", "-o", "pid=,args=").Output()
	if err != nil {
		t.Fatalf("list processes: %v", err)
	}
	var found []int
	for line := range strings.Lines(string(table)) {
		field, arguments, _ := strings.Cut(strings.TrimSpace(line), " ")
		if pid, err := strconv.Atoi(field); err == nil && strings.Contains(arguments, text) {
			found = append(found, pid)
		}
	}
	return found
}
