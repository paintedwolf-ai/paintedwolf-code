//go:build unix

package exec

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// A stop that arrives while the command's shell is starting its next program ends
// that program too. The moment is short: on macOS one signal to the group misses
// such a program in about 7 of 1000 stops, so many commands are stopped there.
func TestAStopEndsAProgramThatIsJustBeingStarted(t *testing.T) {
	const workers, stops = 4, 300
	for worker := range workers {
		t.Run(strconv.Itoa(worker), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			for stop := range stops {
				reported := filepath.Join(dir, strconv.Itoa(stop))
				cmd, cleanup, err := PrepareCommand(context.WithoutCancel(t.Context()), "/bin/sh",
					[]string{"-c", `sleep 20 & echo $! > "$0"; sleep 20`, reported}, ExecOpts{Launch: HostLaunch("exec test")})
				testutil.FailErr(t, "prepare", err)
				group, err := StartInOwnGroup(t.Context(), cmd)
				testutil.FailErr(t, "start", err)
				for {
					if info, err := os.Stat(reported); err == nil && info.Size() > 0 {
						break
					}
				}
				group.Stop()
				_ = group.Wait() // the stopped shell's exit
				cleanup()
				if left := groupMembers(t, cmd.Process.Pid); len(left) > 0 {
					_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
					t.Fatalf("stop %d left %q running", stop, left)
				}
			}
		})
	}
}

// groupMembers returns the processes of a group that can still run, as ps shows them.
func groupMembers(t *testing.T, pgid int) []string {
	t.Helper()
	table, err := exec.Command("ps", "-axo", "pgid=,stat=,pid=,args=").Output()
	testutil.FailErr(t, "list processes", err)
	var members []string
	for line := range strings.Lines(string(table)) {
		if fields := strings.Fields(line); len(fields) > 2 && fields[0] == strconv.Itoa(pgid) && !strings.HasPrefix(fields[1], "Z") {
			members = append(members, strings.TrimSpace(line))
		}
	}
	return members
}
