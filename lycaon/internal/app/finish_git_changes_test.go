package app

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/testutil"
)

// The engine starts its ordered shutdown only once a running change is
// finished, whether or not a desktop is there to hear of it.
func TestShutdownFinishesARunningGitChange(t *testing.T) {
	for name, sink := range map[string]*recordingSink{"desktop": newRecordingSink(), "no desktop": nil} {
		t.Run(name, func(t *testing.T) {
			_, finish, err := gitstate.BeginMutation(t.Context(), gitstate.Change{Command: "merge", Dir: t.TempDir()}, nil)
			testutil.FailErr(t, "begin a change", err)
			app := &ServeApp{}
			if sink != nil {
				app.startup = sink
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				app.finishGitChanges(t.Context())
			}()
			select {
			case <-done:
				t.Error("the shutdown did not wait for the change")
			case <-t.Context().Done():
			default:
			}
			finish()
			<-done
			if sink != nil && !slices.Equal(sink.ending, []string{"stopping"}) {
				t.Fatalf("reported %v, want the shutdown", sink.ending)
			}
		})
	}
}
