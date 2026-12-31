package command

import (
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/hostprocess"
	"github.com/lycaon/lycaon/internal/policycode"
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
	candidates := []procCandidate{{pid: 800, started: 10}, {pid: 20, started: 30}, {pid: 99}}
	if got := selectProcessAge(candidates, true); len(got) != 1 || got[0].pid != 20 {
		t.Fatalf("newest = %+v", got)
	}
	if got := selectProcessAge(candidates, false); len(got) != 1 || got[0].pid != 800 {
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
		"owned": {handle: "owned", number: 1, publicID: process.PID, process: jobProcess{PID: process.PID, Identity: process}, outcome: &jobOutcome{}},
	}}
	ref := strconv.Itoa(jobs.started["owned"].publicID)
	if handle, err := jobs.Resolve(ref); err == nil {
		t.Fatalf("stale PID resolved to %q", handle)
	}
	if reject := toolrejection.AsToolReject(jobs.Signal(t.Context(), ref, "TERM")); reject == nil || reject.Code != policycode.CommandJobUnknown {
		t.Fatalf("stale job signal = %v", reject)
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
