//go:build linux

package exec

import (
	"os"
	"os/exec"
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// A supervised command holds four pipe ends. They are closed with its last report,
// however the command goes, whether or not anybody asks for that report, and whether
// or not its caller releases it.
func TestAnEndedCommandHoldsNoPipe(t *testing.T) {
	openFiles := func() int {
		entries, err := os.ReadDir("/proc/self/fd")
		testutil.FailErr(t, "list the open files", err)
		return len(entries)
	}
	for name, way := range map[string]struct {
		target     string
		unreported bool // the supervisor ends without a word
		unasked    bool // nobody asks for its last report
		fails      bool
	}{
		"it could not start":        {target: "/nonexistent/program", fails: true},
		"its start was not told":    {target: "/bin/true", unreported: true, fails: true},
		"it ended":                  {target: "/bin/true"},
		"nobody waited for its end": {target: "/bin/true", unasked: true},
	} {
		for _, released := range []bool{true, false} {
			var kept []any // what is still referenced cannot be closed by the collector
			run := func() {
				cmd, cleanup, err := superviseCommand(&exec.Cmd{Path: way.target, Args: []string{way.target}}, func() {}, ProcessPriorityNormal)
				testutil.FailErr(t, "supervise", err)
				kept = append(kept, cmd, cleanup)
				if way.unreported {
					cmd.Path = "/bin/true"
				}
				testutil.FailErr(t, "start", cmd.Start())
				_, end, err := supervisorLaunch(cmd)
				if (err != nil) != way.fails {
					t.Fatalf("%s: the launch returned %v", name, err)
				}
				_ = cmd.Wait()
				if end != nil && !way.unasked {
					_, _ = end(cmd.ProcessState)
				}
				if released {
					cleanup()
				}
			}
			run() // whatever the package opens once is open now
			before := openFiles()
			for range 50 {
				run()
			}
			if way.unasked {
				testutil.WaitFor(t, "the last reports are read", func() bool { return openFiles() <= before })
			} else if after := openFiles(); after > before {
				t.Errorf("%s, released %t: %d files were open and %d are", name, released, before, after)
			}
			runtime.KeepAlive(kept)
		}
	}
}
