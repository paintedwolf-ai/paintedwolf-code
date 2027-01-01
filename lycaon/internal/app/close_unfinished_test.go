package app

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

// closeApp closes app at the end of the test and reports what did not end.
func closeApp(t *testing.T, app *ServeApp) {
	t.Helper()
	t.Cleanup(func() {
		if err := app.Close(); err != nil {
			t.Errorf("close the engine: %v", err)
		}
	})
}

// An engine whose work does not end names it, hears nothing more from outside,
// and keeps its store open for that work. Closing again finishes.
func TestCloseDisconnectsAnEngineWhoseWorkDoesNotEnd(t *testing.T) {
	for name, hang := range map[string]func(*ServeApp, <-chan struct{}){
		"runner": func(app *ServeApp, done <-chan struct{}) {
			app.registerBackgroundOneShotRunner("stubborn", func(context.Context) error { <-done; return nil })
		},
		"resource": func(app *ServeApp, done <-chan struct{}) {
			app.resources.Track("stubborn", 21, func(ctx context.Context) error {
				select {
				case <-done:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				done := make(chan struct{})
				app := &ServeApp{resources: newRuntimeResources(t.Context())}
				hang(app, done)
				connected, storeOpen := true, true
				app.resources.TrackInput("observer", 90, func(context.Context) error { connected = false; return nil })
				app.resources.Track("store", 130, func(context.Context) error { storeOpen = false; return nil })
				testutil.FailErr(t, "start", app.startRunners(t.Context()))

				err := app.Close()
				if err == nil || !strings.Contains(err.Error(), "stubborn") {
					t.Errorf("close = %v, want the unfinished work named", err)
				}
				if connected || !storeOpen {
					t.Errorf("connected = %t, store open = %t, want a disconnected engine with an open store", connected, storeOpen)
				}
				close(done)
				testutil.FailErr(t, "close again", app.Close())
				if storeOpen {
					t.Error("the store stayed open after the work ended")
				}
			})
		})
	}
}

// Work that goes on in a disconnected engine still learns which files hold credentials.
func TestDisconnectedEngineStillScreensCredentialFiles(t *testing.T) {
	app := buildServeAppForTest(t)
	testutil.FailErr(t, "disconnect", app.resources.disconnect(t.Context()))
	testutil.FailErr(t, "screen for the work that goes on",
		app.Sessions.Manager.ToolContext.CredentialFiles.Await(t.Context(), tools.CredentialWait{ProjectID: "project"}))
}
