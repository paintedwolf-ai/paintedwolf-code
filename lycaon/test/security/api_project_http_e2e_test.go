package security

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestProjectRemovalCascadeAndSSE(t *testing.T) {
	h := wiring.BuildForTest(t)
	srv := h.Server
	dir := t.TempDir()
	projectRow := CreateTestProjectHTTP(t, srv, dir)

	sess := CreateSessionForProjectHTTP(t, srv, projectRow.ID, wire.SessionPostureBuild)

	hub := h.MemoryHub()
	if hub == nil {
		t.Fatal("in-memory event hub missing")
	}
	evCh, unsubscribe, err := hub.Subscribe(t.Context(), events.Subscription{
		Project: projectRow.ID,
		Viewer:  testutil.HostOwner(),
	})
	testutil.FailErr(t, "subscribe before project removal", err)
	defer unsubscribe()

	assessReq := AuthedRequest(t, http.MethodGet, "/v1/projects/"+projectRow.ID+"/removal-assessment", nil)
	assessW := httptest.NewRecorder()
	srv.ServeHTTP(assessW, assessReq)
	if assessW.Code != http.StatusOK {
		t.Fatalf("removal assessment status = %d body = %s", assessW.Code, assessW.Body.String())
	}
	var assessment wire.ProjectRemovalAssessment
	testutil.FailErr(t, "decode removal assessment", json.Unmarshal(assessW.Body.Bytes(), &assessment))
	operationID := uuid.NewString()
	removal, err := json.Marshal(wire.ProjectRemovalRequest{OperationID: operationID, AssessmentToken: assessment.AssessmentToken})
	testutil.FailErr(t, "encode removal request", err)
	removeReq := AuthedRequest(t, http.MethodPost, "/v1/projects/"+projectRow.ID+"/removals", bytes.NewReader(removal))
	removeReq.Header.Set("Content-Type", "application/json")
	removeW := httptest.NewRecorder()
	srv.ServeHTTP(removeW, removeReq)
	if removeW.Code != http.StatusAccepted {
		t.Fatalf("removal status = %d body = %s", removeW.Code, removeW.Body.String())
	}
	var accepted wire.ProjectRemovalResult
	testutil.FailErr(t, "decode accepted removal", json.Unmarshal(removeW.Body.Bytes(), &accepted))
	if accepted.OperationID != operationID {
		t.Fatalf("accepted removal = %+v", accepted)
	}
	// Deletion runs in the server task group; the operation settles after it drains.
	settleCtx, cancel := context.WithTimeout(t.Context(), BackgroundSettleBudget)
	defer cancel()
	testutil.FailErr(t, "settle project removal", srv.WaitForBackground(settleCtx))
	resultW := httptest.NewRecorder()
	srv.ServeHTTP(resultW, AuthedRequest(t, http.MethodGet, "/v1/projects/"+projectRow.ID+"/removals/"+operationID, nil))
	if resultW.Code != http.StatusOK {
		t.Fatalf("removal outcome status = %d body = %s", resultW.Code, resultW.Body.String())
	}
	var result wire.ProjectRemovalResult
	testutil.FailErr(t, "decode removal result", json.Unmarshal(resultW.Body.Bytes(), &result))
	if result.ProjectState != "deleted" || result.Progress != nil {
		t.Fatalf("removal result = %+v", result)
	}

	getReq := AuthedRequest(t, http.MethodGet, "/v1/projects/"+projectRow.ID, nil)
	getW := httptest.NewRecorder()
	srv.ServeHTTP(getW, getReq)
	if getW.Code != http.StatusNotFound {
		t.Fatalf("get after removal status = %d want 404", getW.Code)
	}

	sessReq := AuthedRequest(t, http.MethodGet, "/v1/sessions/"+sess.ID, nil)
	sessW := httptest.NewRecorder()
	srv.ServeHTTP(sessW, sessReq)
	if sessW.Code != http.StatusNotFound {
		t.Fatalf("get session after project removal status = %d want 404 (body=%s)", sessW.Code, sessW.Body.String())
	}

	hub.FlushDebounced()
	var actions []wire.ProjectEventAction
	for {
		select {
		case env, ok := <-evCh:
			if !ok {
				t.Fatal("event subscription closed unexpectedly")
			}
			if env.Topic != wire.EventTopicProject {
				continue
			}
			var event wire.ProjectEvent
			testutil.FailErr(t, "decode project event", json.Unmarshal(env.Data, &event))
			if event.ID == projectRow.ID {
				actions = append(actions, event.Action)
			}
		default:
			if !slices.Contains(actions, wire.ProjectEventDeleted) {
				t.Fatalf("project %s SSE actions = %v, want a deletion", projectRow.ID, actions)
			}
			return
		}
	}
}

func TestAttachProjectRootDuplicate409(t *testing.T) {
	h := wiring.BuildForTest(t)
	srv := h.Server
	dir := t.TempDir()
	projectRow := CreateTestProjectHTTP(t, srv, dir)

	body := `{"path":"` + dir + `"}`
	req := AuthedRequest(t, http.MethodPost, "/v1/projects/"+projectRow.ID+"/roots", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("duplicate attach status = %d body = %s", w.Code, w.Body.String())
	}
	var errBody struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &errBody); err != nil {
		t.Fatalf("decode conflict body: %v", err)
	}
	if errBody.Code != "duplicate_root" {
		t.Fatalf("code = %q want duplicate_root", errBody.Code)
	}
}

func TestPatchProjectRootDuplicateLabel409(t *testing.T) {
	h := wiring.BuildForTest(t)
	srv := h.Server
	dirA := t.TempDir()
	dirB := t.TempDir()
	projectRow := CreateTestProjectHTTP(t, srv, dirA)

	attach := `{"path":"` + dirB + `"}`
	attachReq := AuthedRequest(t, http.MethodPost, "/v1/projects/"+projectRow.ID+"/roots", strings.NewReader(attach))
	attachReq.Header.Set("Content-Type", "application/json")
	attachW := httptest.NewRecorder()
	srv.ServeHTTP(attachW, attachReq)
	if attachW.Code != http.StatusOK && attachW.Code != http.StatusCreated {
		t.Fatalf("attach second root status = %d body = %s", attachW.Code, attachW.Body.String())
	}
	var withTwo wire.Project
	if err := json.Unmarshal(attachW.Body.Bytes(), &withTwo); err != nil {
		t.Fatalf("decode project: %v", err)
	}
	if len(withTwo.Roots) < 2 {
		t.Fatalf("want 2 roots, got %d", len(withTwo.Roots))
	}
	var primaryLabel, otherID string
	for _, r := range withTwo.Roots {
		if r.IsPrimary {
			primaryLabel = r.Label
		} else {
			otherID = r.ID
		}
	}
	if primaryLabel == "" || otherID == "" {
		t.Fatalf("missing primary label or other root id: roots=%+v", withTwo.Roots)
	}

	patchBody := `{"label":"` + primaryLabel + `"}`
	patchReq := AuthedRequest(t, http.MethodPatch, "/v1/projects/"+projectRow.ID+"/roots/"+otherID, strings.NewReader(patchBody))
	patchReq.Header.Set("Content-Type", "application/json")
	patchW := httptest.NewRecorder()
	srv.ServeHTTP(patchW, patchReq)
	if patchW.Code != http.StatusConflict {
		t.Fatalf("duplicate label status = %d body = %s", patchW.Code, patchW.Body.String())
	}
	var errBody struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(patchW.Body.Bytes(), &errBody); err != nil {
		t.Fatalf("decode conflict body: %v", err)
	}
	if errBody.Code != "duplicate_root_label" {
		t.Fatalf("code = %q want duplicate_root_label", errBody.Code)
	}
}
