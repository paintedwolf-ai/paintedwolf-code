//go:build unix

package command

import (
	"context"
	"io"
	"os"
	"os/exec"
	"strconv"
	"testing"

	"github.com/lycaon/lycaon/internal/hostprocess"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A killed job's process has ended before the host collects it. Its number
// still names the job then.
func TestANumberNamesItsJobUntilTheEndIsRecorded(t *testing.T) {
	child := exec.CommandContext(t.Context(), "/bin/sleep", "30")
	open, err := child.StdoutPipe()
	testutil.FailErr(t, "open the child's output", err)
	testutil.FailErr(t, "start the child", child.Start())
	t.Cleanup(func() { _ = child.Wait() })
	process, err := hostprocess.Observe(child.Process.Pid)
	testutil.FailErr(t, "observe the child", err)
	jobs := &SessionJobs{started: map[string]*shellJob{
		"job": {handle: "job", publicID: process.PID, process: jobProcess{Identity: process, PID: process.PID}},
	}}
	testutil.FailErr(t, "kill the child", child.Process.Kill())
	// The output closes as the process ends; nothing has waited for it yet.
	_, _ = io.ReadAll(open)
	if handle, err := jobs.Resolve(strconv.Itoa(process.PID)); err != nil || handle != "job" {
		t.Fatalf("the ended child's number names %q: %v", handle, err)
	}
}

// Another process can have a job's number once the host has collected the job.
// The program that started the job still waits for it by that number.
func TestAProgramWaitsForItsJobAfterTheNumberWasReused(t *testing.T) {
	process, err := hostprocess.Observe(os.Getpid())
	testutil.FailErr(t, "observe the process that has the number now", err)
	process.Instance += "-before"
	job := &shellJob{handle: "job", publicID: process.PID, process: jobProcess{Identity: process, PID: process.PID}, outcome: &jobOutcome{}}
	jobs := &SessionJobs{started: map[string]*shellJob{"job": job}}
	number := strconv.Itoa(process.PID)
	own := context.WithValue(t.Context(), programJobsKey{}, &programJobs{launches: []*shellJob{job}})
	if handle, err := jobs.ResolveChild(own, number); err != nil || handle != "job" {
		t.Fatalf("the program's own job is %q: %v", handle, err)
	}
	if handle, err := jobs.ResolveChild(t.Context(), number); err == nil {
		t.Fatalf("a program that did not start the job resolved %q", handle)
	}
}
