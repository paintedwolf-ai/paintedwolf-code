package app

import (
	"os"
	"slices"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/testutil"
)

// The engine reports a running Git change before it waits for it, and starts
// its ordered shutdown only once the change is finished.
func TestShutdownFinishesARunningGitChange(t *testing.T) {
	_, finish, err := gitstate.BeginMutation(t.Context(), t.TempDir(), nil)
	testutil.FailErr(t, "begin a change", err)
	sink := newRecordingSink()
	reported := make(chan struct{})
	sink.onEnding = func(step string) {
		if step == "finishing" && len(sink.ending) == 1 {
			close(reported)
		}
	}
	app := &ServeApp{startup: sink}
	done := make(chan struct{})
	go func() {
		defer close(done)
		app.finishGitChanges(t.Context(), nil)
	}()
	<-reported
	select {
	case <-done:
		t.Fatal("the shutdown did not wait for the change")
	default:
	}
	finish()
	<-done
	if last := sink.ending[len(sink.ending)-1]; last != "stopping" || slices.Index(sink.ending, "stopping") != len(sink.ending)-1 {
		t.Fatalf("reported %v, want stopping once, at the end", sink.ending)
	}
}

// A person who asks a second time to stop is not kept by a change that hangs.
func TestASecondStopLeavesARunningGitChange(t *testing.T) {
	_, finish, err := gitstate.BeginMutation(t.Context(), t.TempDir(), nil)
	testutil.FailErr(t, "begin a change", err)
	defer finish()
	again := make(chan os.Signal, 1)
	again <- syscall.SIGTERM
	sink := newRecordingSink()
	(&ServeApp{startup: sink}).finishGitChanges(t.Context(), again)
	if want := []string{"finishing", "stopping"}; !slices.Equal(sink.ending, want) {
		t.Fatalf("reported %v, want %v", sink.ending, want)
	}
}
