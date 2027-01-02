//go:build (darwin && cgo) || linux

package command

import (
	"bytes"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/hostprocess"
	"github.com/lycaon/lycaon/internal/lineage"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func TestProcessFormattingDoesNotFabricateStatisticsOrOwnership(t *testing.T) {
	p := hostprocess.VisibleProcess{Process: hostprocess.Process{PID: 41, ParentPID: 9, UID: 12, Name: "worker", Instance: "current"}, Command: "worker input"}
	var out strings.Builder
	cols, err := parsePsColumns("pid=,ppid=,uid=,pgid=,pcpu=,rss=,tty=,stat=,time=,command=")
	if err != nil {
		t.Fatalf("parse columns: %v", err)
	}
	writePsCustomFormat(t.Context(), &out, cols, []hostprocess.VisibleProcess{p}, nil,
		map[int]jobStatus{41: {Handle: "stale", Process: hostprocess.Process{PID: 41, Instance: "reused"}}})
	if got, want := out.String(), "41 9 12 - - - - - - worker input\n"; got != want {
		t.Fatalf("snapshot row = %q; want %q", got, want)
	}
}

func TestProcessAgeSelectionUsesKernelStartOrder(t *testing.T) {
	candidates := []procCandidate{{process: hostprocess.Process{PID: 800, StartOrder: 10}}, {process: hostprocess.Process{PID: 20, StartOrder: 30}}, {process: hostprocess.Process{PID: 99}}}
	if got := selectProcessAge(candidates, true); len(got) != 1 || got[0].process.PID != 20 {
		t.Fatalf("newest = %+v", got)
	}
	if got := selectProcessAge(candidates, false); len(got) != 1 || got[0].process.PID != 800 {
		t.Fatalf("oldest = %+v", got)
	}
}

func TestNumericJobReferenceRefusesReusedKernelInstance(t *testing.T) {
	process, err := hostprocess.Observe(os.Getpid())
	if err != nil {
		t.Fatalf("observe current process: %v", err)
	}
	current := process
	process.Instance += "-stale"
	jobs := &SessionJobs{started: map[string]*shellJob{
		"owned": {handle: "owned", number: 1, publicID: process.PID, process: jobProcess{Identity: process, PID: process.PID}, outcome: &jobOutcome{}},
	}}
	ref := strconv.Itoa(jobs.started["owned"].publicID)
	if handle, err := jobs.Resolve(ref); err == nil {
		t.Fatalf("stale PID resolved to %q", handle)
	}
	jobs.started["live"] = &shellJob{handle: "live", publicID: current.PID, process: jobProcess{PID: current.PID, Identity: current}}
	if handle, err := jobs.Resolve(ref); err != nil || handle != "live" {
		t.Fatalf("current job = %q, %v", handle, err)
	}
	if handle, err := jobs.Resolve("%1"); err != nil || handle != "owned" {
		t.Fatalf("stable job reference = %q, %v", handle, err)
	}
}

func TestWaitReferenceRequiresUniqueRetainedProcess(t *testing.T) {
	const exited = 1<<31 - 1
	jobs := &SessionJobs{started: map[string]*shellJob{
		"first": {handle: "first", publicID: exited, process: jobProcess{PID: exited}, outcome: &jobOutcome{}},
	}}
	ref := strconv.Itoa(jobs.started["first"].publicID)
	if handle, err := jobs.Resolve(ref); err != nil || handle != "first" {
		t.Fatalf("retained job = %q, %v", handle, err)
	}
	jobs.started["later"] = &shellJob{handle: "later", publicID: exited, process: jobProcess{PID: exited}, outcome: &jobOutcome{}}
	if handle, err := jobs.Resolve(ref); err == nil {
		t.Fatalf("ambiguous PID resolved to %q", handle)
	}
}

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
		result, err := jobs.stop(t.Context(), "kill", stopPlan{signal: "TERM", targets: []stopTarget{target}}, commandprogram.Streams{Error: &stderr}, nil)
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
	_, err = jobs.stop(t.Context(), "kill", stopPlan{signal: "TERM", targets: []stopTarget{{process: process}}}, commandprogram.Streams{}, nil)
	if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.ProcessNotOwned {
		t.Fatalf("stop of a foreign process = %v", err)
	}
}
