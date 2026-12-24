//go:build linux

package confine_test

import (
	"context"
	"os/exec"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine/confinetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A program that waits on a FIFO holds up nobody else in the sandbox.
func TestLinuxOpeningAFIFOWaitsAlone(t *testing.T) {
	self := requireLinuxSandbox(t)
	for name, script := range map[string]string{
		"a writer waits for its reader": `mkfifo p && { echo through > p & } && sleep 1 && echo beside > file && cat p file && wait`,
		"a reader waits for its writer": `mkfifo p && { cat p & } && sleep 1 && echo beside > file && echo through > p && wait && cat file`,
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			sh, err := exec.LookPath("sh")
			testutil.FailErr(t, "find sh", err)
			cmd, cleanup, err := confinetest.Command(ctx, helperBinary(t, self), sh, []string{"-c", script}, denyConfinement(root))
			testutil.FailErr(t, "confine sh", err)
			defer cleanup()
			cmd.Dir, cmd.WaitDelay = root, time.Second
			out, err := cmd.CombinedOutput()
			if got := string(out); err != nil || got != "through\nbeside\n" {
				t.Fatalf("the script printed %q and ended with %v", got, err)
			}
		})
	}
}
