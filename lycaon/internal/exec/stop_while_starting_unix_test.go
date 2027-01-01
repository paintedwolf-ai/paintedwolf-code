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
	"testing"

	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A command that is ended while its shell is starting the next program leaves none
// of them, whether the engine ends it or the companion does once the engine is
// gone. The moment is short: on macOS one signal to the group misses such a program
// in about 7 of 1000 ends, so many commands are ended there. The companion is told
// of a command as the engine tells it: of its supervisor where it has one.
func TestAStopEndsAProgramThatIsJustBeingStarted(t *testing.T) {
	t.Parallel()
	const workers, stops = 4, 300
	for by, endWith := range map[string]func(t *testing.T, cmd *exec.Cmd, group *ProcessGroup){
		"the engine": func(_ *testing.T, _ *exec.Cmd, group *ProcessGroup) {
			group.Stop()
			_ = group.Wait() // the stopped shell's exit
		},
		"the companion": func(t *testing.T, cmd *exec.Cmd, _ *ProcessGroup) {
			leader, ok := osprocess.IncarnationOf(cmd.Process.Pid)
			if !ok {
				t.Fatal("the command has no identity")
			}
			kind := reaperGroup
			if commandSupervisor(cmd) {
				kind = reaperSupervisor
			}
			reap(strings.NewReader(fmt.Sprintf("+%c%d:%d\n", kind, leader.PID, leader.Start)))
		},
	} {
		for worker := range workers {
			t.Run(by+"/"+strconv.Itoa(worker), func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				for stop := range stops {
					reported := filepath.Join(dir, strconv.Itoa(stop))
					cmd, cleanup, err := PrepareCommand(context.WithoutCancel(t.Context()), "/bin/sh",
						[]string{"-c", `sleep 20 & echo $! > "$0"; sleep 20`, reported}, ExecOpts{Launch: HostLaunch("exec test")})
					testutil.FailErr(t, "prepare", err)
					group, err := StartInOwnGroup(t.Context(), cmd)
					testutil.FailErr(t, "start", err)
					leader := cmd.Process.Pid
					for {
						if info, err := os.Stat(reported); err == nil && info.Size() > 0 {
							break
						}
					}
					endWith(t, cmd, group)
					left := groupMembers(t, leader)
					_ = group.Wait() // also ends what the companion left
					cleanup()
					if len(left) > 0 {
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
