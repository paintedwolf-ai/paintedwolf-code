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
	writePsCustomFormat(&out, cols, []hostprocess.VisibleProcess{p}, nil,
		map[int]jobStatus{41: {Handle: "stale", Process: hostprocess.Process{PID: 41, Instance: "reused"}}}, &SessionJobs{})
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
	jobs := &SessionJobs{processes: map[string]jobProcess{"owned": {PID: process.PID, Identity: process}}, order: []string{"owned"}, numbers: map[string]int{"owned": 1}}
	ref := strconv.Itoa(jobs.publicID("owned"))
	if ref != strconv.Itoa(process.PID) {
		t.Fatalf("public number = %q, want PID %d", ref, process.PID)
	}
	if handle, err := jobs.Resolve(ref); err == nil {
		t.Fatalf("stale PID resolved to %q", handle)
	}
	if reject := toolrejection.AsToolReject(jobs.Signal(t.Context(), ref, "TERM")); reject == nil || reject.Code != policycode.CommandJobUnknown {
		t.Fatalf("stale job signal = %v", reject)
	}
	jobs.processes["live"] = jobProcess{PID: current.PID, Identity: current}
	if handle, err := jobs.Resolve(ref); err != nil || handle != "live" {
		t.Fatalf("current job = %q, %v", handle, err)
	}
	if handle, err := jobs.Resolve("%1"); err != nil || handle != "owned" {
		t.Fatalf("stable job reference = %q, %v", handle, err)
	}
}

func TestWaitReferenceRequiresUniqueRetainedProcess(t *testing.T) {
	const exited = 1<<31 - 1
	jobs := &SessionJobs{processes: map[string]jobProcess{"first": {PID: exited}}}
	ref := strconv.Itoa(jobs.publicID("first"))
	if handle, err := jobs.Resolve(ref); err != nil || handle != "first" {
		t.Fatalf("retained job = %q, %v", handle, err)
	}
	jobs.processes["later"] = jobProcess{PID: exited}
	if handle, err := jobs.Resolve(ref); err == nil {
		t.Fatalf("ambiguous PID resolved to %q", handle)
	}
}
