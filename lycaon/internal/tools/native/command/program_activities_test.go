package command_test

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestProgramActivitiesPublishStartsBeforeCallCompletion(t *testing.T) {
	f := newProgramFixture(t)
	releaseFile := filepath.Join(f.Dir, "release")
	t.Cleanup(func() { _ = os.WriteFile(releaseFile, []byte("cleanup\n"), 0o600) })

	var (
		mu          sync.Mutex
		snapshots   []*api.CommandProgramReceipt
		runningOnce sync.Once
		runningSeen = make(chan struct{})
	)
	f.Configure = func(tc *tools.ToolContext) {
		tc.Effects.ReportProgress = func(progress api.ToolProgress) {
			if progress.CommandProgram == nil {
				return
			}
			mu.Lock()
			snapshots = append(snapshots, progress.CommandProgram)
			mu.Unlock()
			for _, activity := range progress.CommandProgram.Activities {
				if activity.Label == "Run process" && activity.State == "running" {
					runningOnce.Do(func() { close(runningSeen) })
				}
			}
		}
	}

	type callOutcome struct {
		output string
		err    error
	}
	done := make(chan callOutcome, 1)
	go func() {
		cmd := "external -- /bin/sh -c " + strconv.Quote("while [ ! -f "+releaseFile+" ]; do sleep 0.05; done; /bin/echo first") + " | head; external -- /bin/echo second"
		out, err := f.call(t, t.Context(), cmd)
		done <- callOutcome{output: out, err: err}
	}()

	select {
	case <-runningSeen:
		testutil.FailErr(t, "release held foreground process", os.WriteFile(releaseFile, []byte("go\n"), 0o600))
	case outcome := <-done:
		t.Fatalf("foreground call completed before running activity was published: err=%v output=%q", outcome.err, outcome.output)
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for running activity before foreground completion")
	case <-t.Context().Done():
		t.Fatal("context ended waiting for running activity")
	}

	var outcome callOutcome
	select {
	case outcome = <-done:
	case <-t.Context().Done():
		t.Fatal("held foreground call did not finish after release")
	}
	testutil.FailErr(t, "run actual observed pipeline and following process", outcome.err)
	if !strings.Contains(outcome.output, "second") {
		t.Fatal("observer changed process output")
	}
	mu.Lock()
	defer mu.Unlock()
	sawRunning := false
	var revision int64
	presented := map[string]bool{}
	for _, snapshot := range snapshots {
		if snapshot.ActivityRevision < revision {
			t.Fatal("live activity revision moved backwards")
		}
		revision = snapshot.ActivityRevision
		current := map[string]bool{}
		for _, activity := range snapshot.Activities {
			current[activity.ID] = true
			if activity.Label == "Run process" && activity.State == "running" {
				sawRunning = true
			}
		}
		for id := range presented {
			if !current[id] {
				t.Fatalf("visible activity %s disappeared", id)
			}
		}
		presented = current
	}
	if !sawRunning || len(presented) < 2 {
		t.Fatalf("missing immediate process activities: %+v", snapshots)
	}
}
