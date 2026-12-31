//go:build linux

package osprocess

import (
	"bufio"
	"os/exec"
	"slices"
	"strconv"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestDescendantsAreTheWholeTreeBelowARoot(t *testing.T) {
	start := func(script string, pids int) (root int, below []int) {
		cmd := exec.Command("sh", "-c", script)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		out, err := cmd.StdoutPipe()
		testutil.FailErr(t, "pipe the root's output", err)
		testutil.FailErr(t, "start root", cmd.Start())
		t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); _ = cmd.Wait() })
		lines := bufio.NewScanner(out)
		for len(below) < pids && lines.Scan() {
			pid, err := strconv.Atoi(lines.Text())
			testutil.FailErr(t, "read pid", err)
			below = append(below, pid)
		}
		return cmd.Process.Pid, below
	}
	_, _ = start(`sleep 30 & echo $!; wait`, 1)
	root, want := start(`sh -c 'sleep 30 & echo $!; wait' & echo $!; wait`, 2)
	found, err := Descendants(root)
	testutil.FailErr(t, "list the tree", err)
	var got []int
	for _, inc := range found {
		if inc.Phase() == PhaseGone {
			t.Errorf("listed %v, which names no process", inc)
		}
		got = append(got, inc.PID)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("below %d are %v, want %v", root, got, want)
	}
}
