package workflowadmin_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestListWorkflowTemplatesWithoutCatalogIsEmpty(t *testing.T) {
	f := newRoutesFixture(t, nil)
	list := decodeOK[wire.WorkflowTemplateListResponse](t, f.do(t, http.MethodGet, "/v1/workflow-templates", "", ""), http.StatusOK)
	if list.Templates == nil || len(list.Templates) != 0 {
		t.Fatalf("templates = %#v", list.Templates)
	}
}

func TestComposeWorkflowRefusesBeforeComposing(t *testing.T) {
	f := newRoutesFixture(t, nil)
	sess := f.createSession(t)
	compose := "/v1/sessions/" + sess.ID + "/workflows/compose"
	fromTemplate := "/v1/sessions/" + sess.ID + "/workflows/compose-from-template"
	persist := "/v1/sessions/" + sess.ID + "/workflows/draft-flow/persist"
	missing := "/v1/sessions/" + uuid.NewString()

	tests := []struct {
		name        string
		path        string
		contentType string
		body        string
		want        wire.ApiErrorCode
	}{
		{name: "compose unknown session", path: missing + "/workflows/compose", contentType: httpio.MediaTypeYAML, body: "id: x\n", want: wire.ApiErrorCodeSessionNotFound},
		{name: "compose json body", path: compose, contentType: httpio.MediaTypeJSON, body: `{}`, want: wire.ApiErrorCodeUnsupportedMediaType},
		{name: "compose bad dry_run", path: compose + "?dry_run=perhaps", contentType: httpio.MediaTypeYAML, body: "id: x\n", want: wire.ApiErrorCodeInvalidQuery},
		{name: "template unknown session", path: missing + "/workflows/compose-from-template", contentType: httpio.MediaTypeJSON, body: `{"template_id":"t"}`, want: wire.ApiErrorCodeSessionNotFound},
		{name: "template malformed", path: fromTemplate, contentType: httpio.MediaTypeJSON, body: `{`, want: wire.ApiErrorCodeInvalidJson},
		{name: "template bad dry_run", path: fromTemplate + "?dry_run=perhaps", contentType: httpio.MediaTypeJSON, body: `{"template_id":"t"}`, want: wire.ApiErrorCodeInvalidQuery},
		{name: "persist unknown session", path: missing + "/workflows/draft-flow/persist", contentType: httpio.MediaTypeJSON, body: `{}`, want: wire.ApiErrorCodeSessionNotFound},
		{name: "persist malformed", path: persist, contentType: httpio.MediaTypeJSON, body: `{`, want: wire.ApiErrorCodeInvalidJson},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wantError(t, f.do(t, http.MethodPost, tt.path, tt.contentType, tt.body), tt.want)
		})
	}
}

func TestApproveBlueprintRequiresTheBoundRunAndCurrentContent(t *testing.T) {
	f := newRoutesFixture(t, nil)
	bp, err := f.blueprints.Create(t.Context(), f.project.ID, "Rate limiter plan", "", "", "# Plan\n\nRefill from a monotonic clock.\n")
	testutil.FailErr(t, "create blueprint", err)
	bound := f.seedRun(t, bp.Path)
	unbound := f.seedRun(t, "")
	approve := "/v1/projects/" + f.project.ID + "/blueprints/" + bp.ID + "/approve"
	body := func(runID, digest string) string {
		return fmt.Sprintf(`{"workflow_run_id":%q,"expected_revision":%d,"content_digest":%q}`, runID, bound.Revision, digest)
	}

	tests := []struct {
		name string
		path string
		body string
		want wire.ApiErrorCode
	}{
		{name: "unknown project", path: "/v1/projects/" + uuid.NewString() + "/blueprints/" + bp.ID + "/approve", body: body(bound.ID, "d"), want: wire.ApiErrorCodeProjectNotFound},
		{name: "unknown blueprint", path: "/v1/projects/" + f.project.ID + "/blueprints/" + uuid.NewString() + "/approve", body: body(bound.ID, "d"), want: wire.ApiErrorCodeBlueprintNotFound},
		{name: "malformed", path: approve, body: `{`, want: wire.ApiErrorCodeInvalidJson},
		{name: "run bound elsewhere", path: approve, body: body(unbound.ID, "d"), want: wire.ApiErrorCodeWorkflowRunNotActive},
		{name: "unknown run", path: approve, body: body(uuid.NewString(), "d"), want: wire.ApiErrorCodeWorkflowRunNotFound},
		{name: "stale content", path: approve, body: body(bound.ID, "sha256:stale"), want: wire.ApiErrorCodeBlueprintContentConflict},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wantError(t, f.postJSON(t, tt.path, tt.body), tt.want)
		})
	}

	still, err := f.blueprints.Get(t.Context(), f.project.ID, bp.Path)
	testutil.FailErr(t, "reload blueprint", err)
	if still.Status != wire.BlueprintStatusDraft {
		t.Fatalf("refused approval changed blueprint status to %s", still.Status)
	}
}

func TestApproveBlueprintRefusesInvalidTasksWithStructuredDetails(t *testing.T) {
	f := newRoutesFixture(t, nil)
	content := "# Overlapping tasks\n\n<!-- lycaon:tasks " +
		`[{"id":"a","title":"Task A","files":["pkg/shared.go"]},{"id":"b","title":"Task B","files":["pkg/shared.go"]}]` +
		" -->\n"
	bp, err := f.blueprints.Create(t.Context(), f.project.ID, "Overlapping tasks", "", "", content)
	testutil.FailErr(t, "create blueprint", err)
	bound := f.seedRun(t, bp.Path)
	approve := "/v1/projects/" + f.project.ID + "/blueprints/" + bp.ID + "/approve"
	reqBody := fmt.Sprintf(
		`{"workflow_run_id":%q,"expected_revision":%d,"content_digest":%q}`,
		bound.ID,
		bound.Revision,
		blueprint.ContentDigest(bp.Content),
	)

	rec := f.postJSON(t, approve, reqBody)
	wantError(t, rec, wire.ApiErrorCodeHumanApprovalNotReady)
	var resp wire.ErrorResponse
	testutil.FailErr(t, "decode error response", json.Unmarshal(rec.Body.Bytes(), &resp))
	if !strings.Contains(resp.Message, "overlapping write paths") {
		t.Fatalf("message = %q, want overlapping write paths reason", resp.Message)
	}
	if resp.Details["reason"] != "write_paths_overlap" {
		t.Fatalf("details.reason = %#v, want write_paths_overlap", resp.Details["reason"])
	}
	if resp.Details["task"] != "a" {
		t.Fatalf("details.task = %#v, want a", resp.Details["task"])
	}
	if resp.Details["other_task"] != "b" {
		t.Fatalf("details.other_task = %#v, want b", resp.Details["other_task"])
	}
}

func TestLaunchBlueprintRefusesIncompatibleTargets(t *testing.T) {
	f := newRoutesFixture(t, nil)
	bp, err := f.blueprints.Create(t.Context(), f.project.ID, "Launch plan", "", "", "# Plan\n")
	testutil.FailErr(t, "create blueprint", err)
	launch := "/v1/projects/" + f.project.ID + "/blueprints/" + bp.ID + "/launch"

	wantError(t, f.postJSON(t, "/v1/projects/"+f.project.ID+"/blueprints/"+uuid.NewString()+"/launch", `{}`), wire.ApiErrorCodeBlueprintNotFound)
	wantError(t, f.postJSON(t, launch, `{`), wire.ApiErrorCodeInvalidJson)
	wantError(t, f.postJSON(t, launch, `{"target_workflow_id":"no-such-workflow"}`), wire.ApiErrorCodeBlueprintLaunchIncompatible)

	sessions, err := f.sessions.Sessions.List(t.Context())
	testutil.FailErr(t, "list sessions", err)
	if len(sessions) != 0 {
		t.Fatalf("refused launch materialized %d sessions", len(sessions))
	}
}

// A launch the engine stopped in leaves no chat behind; every chat a launch
// finished, or a person has written in, stays.
func TestAnInterruptedLaunchLeavesNoChat(t *testing.T) {
	f := newRoutesFixture(t, nil)
	bp, err := f.blueprints.Create(t.Context(), f.project.ID, "Launch plan", "", "", "# Plan\n")
	testutil.FailErr(t, "create blueprint", err)
	kept := map[string]string{"created": f.createSession(t).ID}
	for name, body := range map[string]string{"armed": `{"target_workflow_id":"plan","defer_start":true}`, "started": `{"target_workflow_id":"plan"}`} {
		launched := decodeOK[wire.LaunchBlueprintResponse](t, f.postJSON(t, "/v1/projects/"+f.project.ID+"/blueprints/"+bp.ID+"/launch", body), http.StatusCreated)
		kept[name] = launched.SessionID
	}
	stopped := func() *wire.Session {
		chat, err := f.lifecycle.MaterializeSession(t.Context(), wire.CreateSessionRequest{ProjectID: f.project.ID, Posture: wire.SessionPostureSpec})
		testutil.FailErr(t, "store the launch's chat", err)
		return chat
	}
	written := stopped().ID
	testutil.FailErr(t, "write in the chat", f.sessions.Transcript.AppendMessages(t.Context(), written, wire.Message{Role: wire.MessageRoleUser, Content: "hello"}))
	kept["written in"] = written
	accepted := stopped()
	_, _, err = f.sessions.Submissions.PutPromptSubmission(t.Context(), store.PromptSubmission{
		ID: uuid.NewString(), SessionID: accepted.ID, ProjectID: accepted.ProjectID, InputDigest: "digest", InputJSON: "{}",
		Origin: store.PromptSubmissionOriginUser, SubmittedBy: accepted.OwnerPersonID,
	})
	testutil.FailErr(t, "accept a prompt in the chat", err)
	kept["prompted"] = accepted.ID
	empty := stopped().ID

	testutil.FailErr(t, "recover chats", f.lifecycle.RemoveUnfinishedLaunches(t.Context()))
	if _, err := f.sessions.Sessions.Get(t.Context(), empty); !errors.Is(err, store.ErrSessionNotFound) {
		t.Errorf("interrupted launch's chat read = %v, want it gone", err)
	}
	for name, id := range kept {
		if _, err := f.sessions.Sessions.Get(t.Context(), id); err != nil {
			t.Errorf("%s chat: %v", name, err)
		}
	}
}
