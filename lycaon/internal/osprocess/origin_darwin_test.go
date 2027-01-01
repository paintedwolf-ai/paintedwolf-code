//go:build darwin && cgo

package osprocess

import (
	"bufio"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// A program that its parent has left goes on naming that parent, not whoever the
// kernel gave it to.
func TestAnOriginOutlivesTheParent(t *testing.T) {
	cmd := exec.Command("/bin/sh", "-c", `echo ready; read go; sleep 20 >/dev/null 2>&1 & echo $!`)
	in, err := cmd.StdinPipe()
	testutil.FailErr(t, "open the input", err)
	out, err := cmd.StdoutPipe()
	testutil.FailErr(t, "open the output", err)
	testutil.FailErr(t, "start", cmd.Start())
	lines := bufio.NewReader(out)
	_, err = lines.ReadString('\n')
	testutil.FailErr(t, "read that the shell runs", err)
	parent, ok := IncarnationOf(cmd.Process.Pid)
	run, _, known := parent.Origin()
	if !ok || !known {
		t.Fatal("the shell has no identity")
	}
	_, err = in.Write([]byte("\n"))
	testutil.FailErr(t, "let the shell go on", err)
	line, err := lines.ReadString('\n')
	testutil.FailErr(t, "read the program's ID", err)
	pid, err := strconv.Atoi(strings.TrimSpace(line))
	testutil.FailErr(t, "read the program's ID", err)
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	testutil.FailErr(t, "wait for the shell", cmd.Wait())
	program, ok := IncarnationOf(pid)
	_, startedBy, known := program.Origin()
	if !ok || !known || startedBy != run {
		t.Errorf("the program was started by %d, want %d", startedBy, run)
	}
}
