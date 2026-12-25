//go:build darwin || linux

package exec

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A command that is ended while its shell is starting the next program leaves none
// of them, whether the engine ends it or the companion does once the engine is
// gone. The moment is short: on macOS one signal to the group misses such a program
// in about 7 of 1000 ends, so many commands are ended there.
func TestAStopEndsAProgramThatIsJustBeingStarted(t *testing.T) {
	t.Parallel()
	const workers, stops = 4, 300
	for by, begin := range map[string]func(t *testing.T, script []string) (leader int, end func()){
		"the engine": func(t *testing.T, script []string) (int, func()) {
			cmd, cleanup, err := PrepareCommand(context.WithoutCancel(t.Context()), script[0], script[1:], ExecOpts{Launch: HostLaunch("exec test")})
			testutil.FailErr(t, "prepare", err)
			group, err := StartInOwnGroup(t.Context(), cmd)
			testutil.FailErr(t, "start", err)
			return cmd.Process.Pid, func() {
				group.Stop()
				_ = group.Wait() // the stopped shell's exit
				cleanup()
			}
		},
		"the companion": func(t *testing.T, script []string) (int, func()) {
			cmd := exec.Command(script[0], script[1:]...)
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			testutil.FailErr(t, "start", cmd.Start())
			leader, ok := osprocess.IncarnationOf(cmd.Process.Pid)
			if !ok {
				t.Fatal("the shell has no identity")
			}
			return leader.PID, func() {
				reap(strings.NewReader(fmt.Sprintf("+g%d:%d\n", leader.PID, leader.Start)))
				_ = cmd.Wait() // the killed shell's exit
			}
		},
	} {
		for worker := range workers {
			t.Run(by+"/"+strconv.Itoa(worker), func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				for stop := range stops {
					reported := filepath.Join(dir, strconv.Itoa(stop))
					leader, end := begin(t, []string{"/bin/sh", "-c", `sleep 20 & echo $! > "$0"; sleep 20`, reported})
					for {
						if info, err := os.Stat(reported); err == nil && info.Size() > 0 {
							break
						}
					}
					end()
					if left := groupMembers(t, leader); len(left) > 0 {
						_ = syscall.Kill(-leader, syscall.SIGKILL)
						t.Fatalf("end %d left %q running", stop, left)
					}
				}
			})
		}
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
