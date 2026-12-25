//go:build unix

package worker

import (
	"fmt"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
)

// startWriter starts a command as the engine does, in a session of its own. Its
// shell leaves a program that keeps writing into dir, then runs rest.
func startWriter(t *testing.T, dir, rest string) (*osexec.Cmd, osprocess.Incarnation) {
	t.Helper()
	reported := filepath.Join(t.TempDir(), "writer.pid")
	cmd := osexec.Command("/bin/sh", "-c", `(trap '' TERM HUP; while :; do echo more >> "$WRITTEN"; sleep 0.02; done) 2>/dev/null &
echo $! > "$REPORTED.tmp" && mv "$REPORTED.tmp" "$REPORTED"; `+rest)
	cmd.Env = append(os.Environ(), "WRITTEN="+filepath.Join(dir, "written"), "REPORTED="+reported)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	testutil.FailErr(t, "start command", cmd.Start())
	var pid int
	testutil.WaitFor(t, "the program reports", func() bool {
		raw, err := os.ReadFile(reported)
		if err == nil {
			pid, err = strconv.Atoi(strings.TrimSpace(string(raw)))
		}
		return err == nil
	})
	writer, ok := osprocess.IncarnationOf(pid)
	if !ok {
		t.Fatal("the program ended at once")
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	return cmd, writer
}

// A worker's folder goes only when every program started there has ended, not only
// the command that started it, whatever kind of folder it is. Until then releasing
// it fails, and releasing it again finds the program. The mounted view has no
// kernel mount here; the processes and their settlement are real.
func TestAWorkersFolderOutlivesEveryProgramStartedThere(t *testing.T) {
	for kind, selector := range map[string]func() *adapter.Selector{
		"mounted": fixtureMountedSelector, "materialized": func() *adapter.Selector { return nil },
	} {
		for name, tc := range map[string]struct {
			rest string
			// ended says that the command itself has ended before the release.
			ended bool
		}{
			"the command runs":                   {rest: "wait"},
			"the command ended, its program not": {rest: "exit 0", ended: true},
		} {
			for _, another := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/another command was started %t", kind, name, another), func(t *testing.T) {
					fixture := newLayeredWorkerFixture(t, selector())
					task := fixture.claim(t)
					record := workspace.BranchProcessRecorder(task.WorkspaceRoot)
					cmd, writer := startWriter(t, task.WorkspaceRoot, tc.rest)
					testutil.FailErr(t, "record command", record(cmd.Process.Pid))
					waited := make(chan struct{})
					go func() { _ = cmd.Wait(); close(waited) }()
					if tc.ended {
						testutil.AwaitClosed(t, "the command ends", waited)
					}
					if another {
						next := osexec.Command("/bin/sh", "-c", "exit 0")
						testutil.FailErr(t, "start another command", next.Start())
						testutil.FailErr(t, "record another command", record(next.Process.Pid))
						testutil.FailErr(t, "wait for another command", next.Wait())
					}
					destroy := func() error {
						return fixture.manager.DestroyWorkerWorkspace(t.Context(), &workspace.Binding{ID: task.ID, Root: task.WorkspaceRoot})
					}
					err := destroy()
					if err == nil && writer.Phase().MayRun() {
						t.Fatal("the folder was released while a program started there still runs")
					}
					if err != nil {
						if _, statErr := os.Stat(task.WorkspaceRoot); statErr != nil {
							t.Fatalf("the release failed with %v and the folder went: %v", err, statErr)
						}
						testutil.FailErr(t, "end the program", syscall.Kill(writer.PID, syscall.SIGKILL))
						testutil.WaitFor(t, "the program ends", func() bool { return !writer.Phase().MayRun() })
						testutil.FailErr(t, "release again", destroy())
					}
					if _, statErr := os.Stat(task.WorkspaceRoot); !os.IsNotExist(statErr) {
						t.Fatalf("the released folder is still there: %v", statErr)
					}
				})
			}
		}
	}
}
