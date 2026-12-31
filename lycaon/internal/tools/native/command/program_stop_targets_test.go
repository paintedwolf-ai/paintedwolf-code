//go:build (darwin && cgo) || linux

package command

import (
	"bytes"
	"os"
	"os/exec"
	"strconv"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/hostprocess"
	"github.com/lycaon/lycaon/internal/lineage"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// A process number passed on to another process of the same session does not
// carry the stop with it, and a process of nobody's session is refused.
func TestStopSignalsOnlyTheBoundProcessInstance(t *testing.T) {
	line, err := lineage.Open("command:call_1", "task")
	testutil.FailErr(t, "open lineage", err)
	t.Cleanup(func() { _ = line.Close() })
	start := func(files ...*os.File) (*exec.Cmd, chan struct{}) {
		child := exec.Command("/bin/sleep", "60")
		child.ExtraFiles = files
		testutil.FailErr(t, "start child", child.Start())
		done := make(chan struct{})
		go func() { _ = child.Wait(); close(done) }()
		t.Cleanup(func() { _ = child.Process.Kill(); <-done })
		return child, done
	}
	child, done := start(line.ChildFile())
	line.Started()
	foreign, _ := start()
	jobs := &SessionJobs{SessionID: "task", Registry: bgprocess.NewRegistry(bgprocess.Config{}, bgprocess.Hooks{}), started: map[string]*shellJob{}}

	target, running, err := jobs.stopTarget(t.Context(), strconv.Itoa(child.Process.Pid))
	testutil.FailErr(t, "bind the child", err)
	if !running || target.process.PID != child.Process.Pid {
		t.Fatalf("target = %+v, running %v", target, running)
	}
	stop := func(target stopTarget) (int, string) {
		t.Helper()
		var stderr bytes.Buffer
		result, err := jobs.stop(t.Context(), "kill", stopPlan{signal: "TERM", targets: []stopTarget{target}}, commandprogram.Streams{Error: &stderr})
		testutil.FailErr(t, "stop", err)
		return result.Status, stderr.String()
	}
	earlier := target
	earlier.process.Instance += "0"
	if status, stderr := stop(earlier); status != 1 || stderr == "" {
		t.Fatalf("stop of an ended instance = %d %q", status, stderr)
	}
	if !hostprocess.IsCurrent(target.process) {
		t.Fatal("the process that took the number was stopped")
	}
	if status, stderr := stop(target); status != 0 || stderr != "" {
		t.Fatalf("stop = %d %q", status, stderr)
	}
	<-done

	_, _, err = jobs.stopTarget(t.Context(), strconv.Itoa(foreign.Process.Pid))
	if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.ProcessNotOwned {
		t.Fatalf("foreign process = %v", err)
	}
	process, err := hostprocess.Observe(foreign.Process.Pid)
	testutil.FailErr(t, "observe foreign process", err)
	_, err = jobs.stop(t.Context(), "kill", stopPlan{signal: "TERM", targets: []stopTarget{{process: process}}}, commandprogram.Streams{})
	if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.ProcessNotOwned {
		t.Fatalf("stop of a foreign process = %v", err)
	}
}
