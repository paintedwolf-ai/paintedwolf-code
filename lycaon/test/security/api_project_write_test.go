package security

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// heldBody is a request body that the handler waits for.
type heldBody struct {
	io.Reader
	reached, send chan struct{}
}

func (b *heldBody) Read(p []byte) (int, error) {
	select {
	case <-b.reached:
	default:
		close(b.reached)
	}
	<-b.send
	return b.Reader.Read(p)
}
func (*heldBody) Close() error { return nil }

func (f rewindFixture) serve(r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	f.h.Server.ServeHTTP(w, r)
	return w
}

func TestDetachWaitsForARunningRewind(t *testing.T) {
	f := newRewindFixture(t)
	target, _, _, request := f.changeNote(t)
	var rootID string
	testutil.FailErr(t, "find the root", f.h.DB.QueryRowContext(t.Context(), `SELECT id FROM project_roots WHERE project_id=? AND is_primary=1`, f.projectID).Scan(&rootID))

	body := &heldBody{Reader: strings.NewReader(request), reached: make(chan struct{}), send: make(chan struct{})}
	rewind := AuthedRequest(t, http.MethodPost, "/v1/sessions/"+f.sessionID+"/rewind", nil)
	rewind.Body, rewind.ContentLength = body, int64(len(request))
	rewind.Header.Set("Content-Type", "application/json")
	rewound := make(chan *httptest.ResponseRecorder, 1)
	go func() { rewound <- f.serve(rewind) }()
	testutil.AwaitClosed(t, "the rewind", body.reached)

	removal := "/v1/projects/" + f.projectID + "/removals"
	operationID := uuid.NewString()
	order, err := json.Marshal(wire.ProjectRemovalRequest{OperationID: operationID, RootID: rootID})
	testutil.FailErr(t, "encode the detach", err)
	detach := AuthedRequest(t, http.MethodPost, removal, strings.NewReader(string(order)))
	detach.Header.Set("Content-Type", "application/json")
	if got := f.serve(detach); got.Code != http.StatusAccepted {
		t.Fatalf("detach = %d: %s", got.Code, got.Body)
	}
	gate := f.h.Server.Sources.Workspace.MutationGate
	testutil.WaitFor(t, "the detach to hold the project", func() bool {
		release, err := gate.BeginRuntime(f.projectID)
		if err == nil {
			release()
		}
		return err != nil
	})
	close(body.send)
	if got := <-rewound; got.Code != http.StatusOK {
		t.Fatalf("rewind = %d: %s", got.Code, got.Body)
	}
	restored, err := os.ReadFile(target)
	testutil.FailErr(t, "read the restored file", err)
	if string(restored) != "before" {
		t.Errorf("file = %q, want the content before the turn", restored)
	}
	testutil.WaitFor(t, "the folder to be detached", func() bool {
		var result wire.ProjectRemovalResult
		w := f.serve(AuthedRequest(t, http.MethodGet, removal+"/"+operationID, nil))
		testutil.FailErr(t, "decode the removal", json.Unmarshal(w.Body.Bytes(), &result))
		if result.FailureCode != "" {
			t.Fatalf("detach = %s", w.Body)
		}
		return result.Progress == nil && result.RootState == "removed"
	})
}

func TestRewindGoesOnBesideTheTurnOfAnotherChat(t *testing.T) {
	f := newRewindFixture(t)
	_, _, _, request := f.changeNote(t)
	release, err := f.h.Server.Sources.Workspace.MutationGate.AwaitTurn(t.Context(), f.projectID, false)
	testutil.FailErr(t, "begin the turn of another chat", err)
	defer release()
	OpenAPIPostJSON[wire.RewindSessionResponse](t, f.base, "/v1/sessions/{id}/rewind", map[string]string{"id": f.sessionID}, request, http.StatusOK)
}

func TestProjectWritesAreRefusedDuringADetach(t *testing.T) {
	f := newRewindFixture(t)
	gate := f.h.Server.Sources.Workspace.MutationGate
	_, err := gate.BeginDrainingMutation(f.projectID)
	testutil.FailErr(t, "begin the detach", err)
	defer gate.EndMutation(f.projectID)

	project, chat, other := "/v1/projects/"+f.projectID, "/v1/sessions/"+f.sessionID, uuid.NewString()
	repo := project + "/git/repos/" + other
	replace, err := json.Marshal(wire.SearchReplaceApplyRequest{OperationID: other, Query: "before", OriginProjectID: f.projectID})
	testutil.FailErr(t, "encode the replacement", err)
	for _, write := range []struct{ method, path, body string }{
		{http.MethodPost, chat + "/rewind", ""},
		{http.MethodPut, chat + "/git-worktree", ""},
		{http.MethodPost, chat + "/git-worktree/land", ""},
		{http.MethodPost, chat + "/workflows/plan/persist", ""},
		{http.MethodPost, chat + "/worker-workspaces/" + other + "/restore", ""},
		{http.MethodPost, chat + "/artifacts", ""},
		{http.MethodPost, project + "/blueprints", ""},
		{http.MethodPatch, project + "/blueprints/" + other, ""},
		{http.MethodDelete, project + "/blueprints/" + other, ""},
		{http.MethodPost, project + "/git/repos", ""},
		{http.MethodPost, repo + "/checkout", ""},
		{http.MethodPost, repo + "/commit", ""},
		{http.MethodPost, repo + "/stash", ""},
		{http.MethodPost, repo + "/discard", ""},
		{http.MethodPost, repo + "/pull", ""},
		{http.MethodPost, project + "/attachments", ""},
		{http.MethodDelete, project + "/artifacts/" + other, ""},
		{http.MethodPost, project + "/findings/ignores", ""},
		{http.MethodDelete, project + "/findings/ignores/" + other, ""},
		{http.MethodPatch, project + "/scanners/opengrep", ""},
		{http.MethodDelete, project + "/scanners", ""},
		{http.MethodPost, "/v1/search/replace/apply", string(replace)},
	} {
		t.Run(write.method+" "+write.path, func(t *testing.T) {
			var body io.Reader
			if write.body != "" {
				body = strings.NewReader(write.body)
			}
			w := f.serve(AuthedRequest(t, write.method, write.path, body))
			var got wire.ErrorResponse
			testutil.FailErr(t, "decode the answer", json.Unmarshal(w.Body.Bytes(), &got))
			if w.Code != http.StatusConflict || got.Code != wire.ApiErrorCodeProjectMutationInProgress {
				t.Errorf("answer = %d %s, want 409 %s", w.Code, w.Body, wire.ApiErrorCodeProjectMutationInProgress)
			}
		})
	}
}
