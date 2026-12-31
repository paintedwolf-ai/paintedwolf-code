package command

import (
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/hostprocess"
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
	process.Instance += "-stale"
	jobs := &SessionJobs{started: map[string]*shellJob{
		"owned": {handle: "owned", number: 1, publicID: process.PID, process: jobProcess{Identity: process, PID: process.PID}},
	}}
	if handle, err := jobs.Resolve(strconv.Itoa(process.PID)); err == nil {
		t.Fatalf("stale PID resolved to %q", handle)
	}
	if handle, err := jobs.Resolve("%1"); err != nil || handle != "owned" {
		t.Fatalf("stable job reference = %q, %v", handle, err)
	}
}
