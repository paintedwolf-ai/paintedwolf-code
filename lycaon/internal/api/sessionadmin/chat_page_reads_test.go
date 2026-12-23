package sessionadmin_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	wire "github.com/lycaon/lycaon/pkg/api"
)

var errUnreadable = errors.New("storage unreadable")

type unreadableProgress struct{ progress.Store }

func (unreadableProgress) Snapshot(context.Context, string) (progress.Snapshot, error) {
	return progress.Snapshot{}, errUnreadable
}

type fixedFrame struct {
	run wire.CoordinatorRunContext
	err error
}

func (f fixedFrame) BuildCoordinatorTurnFrame(context.Context, string, *wire.Session) (inject.CoordinatorTurnFrame, error) {
	return inject.CoordinatorTurnFrame{RunContext: f.run}, f.err
}

// A chat page is whole or it is an error: a part that could not be read is never
// shown as empty. A run that cannot continue was read, so its chat still opens.
func TestSessionBootstrapReportsFailedReads(t *testing.T) {
	run := wire.CoordinatorRunContext{RunID: "run-1", WorkflowID: "review", CurrentPhase: "check"}
	for _, tc := range []struct {
		name     string
		progress bool
		frame    error
		status   int
	}{
		{name: "everything read", status: http.StatusOK},
		{name: "progress unreadable", progress: true, status: http.StatusInternalServerError},
		{name: "coordinator unreadable", frame: errUnreadable, status: http.StatusInternalServerError},
		{name: "run cannot accept work", frame: &runstate.NotRunnableError{RunID: run.RunID, Reason: runstate.ReviewBlockedReason}, status: http.StatusOK},
		{name: "workflow version gone", frame: &runstate.WorkflowVersionUnavailableError{WorkflowID: run.WorkflowID, Version: "1"}, status: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, _, sess := contractfixture.NewCheckpointHandlerFixture(t)
			bootstrap := server.Admin.SessionAdmin.Bootstrap
			if tc.progress {
				bootstrap.ProgressStore = unreadableProgress{bootstrap.ProgressStore}
			}
			bootstrap.Sessions.SetCoordinatorTurnFrameSource(fixedFrame{run: run, err: tc.frame})
			w := httptest.NewRecorder()
			server.ServeHTTP(w, contractfixture.NewAuthedRequest(http.MethodGet, "/v1/sessions/"+sess.ID+"/bootstrap", nil))
			if w.Code != tc.status {
				t.Fatalf("status = %d, want %d: %s", w.Code, tc.status, w.Body.String())
			}
			if tc.status != http.StatusOK {
				return
			}
			var page wire.SessionBootstrap
			testutil.FailErr(t, "decode chat page", json.Unmarshal(w.Body.Bytes(), &page))
			if page.Coordinator.RunID != run.RunID || page.Coordinator.WorkflowID != run.WorkflowID || page.Coordinator.CurrentPhase != run.CurrentPhase {
				t.Fatalf("coordinator = %+v, want %+v", page.Coordinator, run)
			}
		})
	}
}
