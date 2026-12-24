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

const fifoOutlivesSignals = `
import os, signal, sys, threading, time
os.mkfifo("p")
gives_up = sys.argv[1] == "gives up"
def on_alarm(*_):
    if gives_up: raise InterruptedError
signal.signal(signal.SIGALRM, on_alarm)
signal.setitimer(signal.ITIMER_REAL, 1)
def read():
    time.sleep(2)
    with open("p") as p: sys.stdout.write(p.read())
if not gives_up: threading.Thread(target=read).start()
try:
    with open("p", "w") as p: p.write("through\n")
except InterruptedError:
    with open("file", "w"): pass
    time.sleep(1)
    # Reading a FIFO that has no writer finds its end; one that has blocks.
    end = os.open("p", os.O_RDONLY | os.O_NONBLOCK)
    print("nobody left" if os.read(end, 1) == b"" else "data")
`

// A program that waits on a FIFO holds up nobody else in the sandbox, and its
// wait lasts exactly as long as the program is in its open.
func TestLinuxOpeningAFIFOWaitsAlone(t *testing.T) {
	self := requireLinuxSandbox(t)
	for _, tc := range []struct {
		name, want string
		argv       []string
	}{
		{"a writer waits for its reader", "through\nbeside\n", []string{"sh", "-c",
			`mkfifo p && { echo through > p & } && sleep 1 && echo beside > file && cat p file && wait`}},
		{"a reader waits for its writer", "through\nbeside\n", []string{"sh", "-c",
			`mkfifo p && { cat p & } && sleep 1 && echo beside > file && echo through > p && wait && cat file`}},
		{"a writer that was ended leaves nothing", "through\n", []string{"sh", "-c",
			`mkfifo p; echo gone > p & k=$!; sleep 1; kill $k; wait $k; sleep 1; cat p & sleep 1; echo through > p; wait`}},
		{"a writer outlasts another that was ended", "through\n", []string{"sh", "-c",
			`mkfifo p; echo through > p & echo gone > p & k=$!; sleep 1; kill $k; wait $k; sleep 1; cat p; wait`}},
		{"a signal does not end the wait", "through\n", []string{"python3", "-I", "-c", fifoOutlivesSignals, "goes on"}},
		{"a program that gave up leaves nothing", "nobody left\n", []string{"python3", "-I", "-c", fifoOutlivesSignals, "gives up"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			program, err := exec.LookPath(tc.argv[0])
			testutil.FailErr(t, "find the program", err)
			cmd, cleanup, err := confinetest.Command(ctx, helperBinary(t, self), program, tc.argv[1:], denyConfinement(root))
			testutil.FailErr(t, "confine the program", err)
			defer cleanup()
			cmd.Dir, cmd.WaitDelay = root, time.Second
			out, err := cmd.CombinedOutput()
			if got := string(out); err != nil || got != tc.want {
				t.Fatalf("the program printed %q and ended with %v, want %q", got, err, tc.want)
			}
		})
	}
}
