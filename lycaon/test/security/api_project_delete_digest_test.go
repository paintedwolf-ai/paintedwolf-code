package security

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

type removalDigestReq struct {
	OperationID      string   `json:"operation_id"`
	AssessmentToken  string   `json:"assessment_token"`
	RemoveExtensions []string `json:"remove_extensions"`
	Force            bool     `json:"force"`
	DependentsDigest string   `json:"dependents_digest,omitempty"`
}

type removalDigestResp struct {
	OperationID      string         `json:"operation_id"`
	ProjectID        string         `json:"project_id"`
	ProjectState     string         `json:"project_state"`
	FailureCode      string         `json:"failure_code"`
	DependentsDigest string         `json:"dependents_digest"`
	Progress         map[string]any `json:"progress"`
}

func postProjectRemovalAndWait(t *testing.T, h *wiring.Harness, projectID string, req removalDigestReq) removalDigestResp {
	t.Helper()
	body, err := json.Marshal(req)
	testutil.FailErr(t, "marshal removal request", err)
	httpReq := AuthedRequest(t, http.MethodPost, "/v1/projects/"+projectID+"/removals", bytes.NewReader(body))
	httpReq.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.Server.ServeHTTP(w, httpReq)
	if w.Code != http.StatusAccepted {
		t.Fatalf("POST removals status = %d want 202; body=%s", w.Code, w.Body.String())
	}
	var res removalDigestResp
	testutil.FailErr(t, "decode removal response", json.Unmarshal(w.Body.Bytes(), &res))
	deadline := time.Now().Add(15 * time.Second)
	for res.Progress != nil || res.ProjectState == "unknown" {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for project removal %s to settle: %+v", req.OperationID, res)
		}
		time.Sleep(25 * time.Millisecond)
		getReq := AuthedRequest(t, http.MethodGet, "/v1/projects/"+projectID+"/removals/"+req.OperationID, nil)
		getW := httptest.NewRecorder()
		h.Server.ServeHTTP(getW, getReq)
		if getW.Code != http.StatusOK {
			t.Fatalf("GET removal status = %d want 200; body=%s", getW.Code, getW.Body.String())
		}
		testutil.FailErr(t, "decode polled removal", json.Unmarshal(getW.Body.Bytes(), &res))
	}
	return res
}

func TestProjectDeleteDigestBindingRejectsChangedDependentsBeforeSideEffects(t *testing.T) {
	h := wiring.BuildForTest(t)
	httpSrv := httptest.NewServer(h.Server)
	t.Cleanup(httpSrv.Close)
	base := httpSrv.URL
	ctx := t.Context()

	dir := t.TempDir()
	proj := CreateAPIProjectAtPath(t, base, dir)
	rootID := proj.Roots[0].ID

	sess := OpenAPIPostJSON[wire.Session](t, base, "/v1/sessions", nil,
		`{"project_id":"`+proj.ID+`","posture":"build"}`, http.StatusAccepted)

	_, err := h.Workers.Queue.Enqueue(ctx, wire.WorkerTask{
		Prompt:          "delete-fixture-1",
		Brief:           "delete-fixture-1",
		ID:              "job-del-reviewed-1",
		ParentSessionID: sess.ID,
		ProjectID:       proj.ID,
		WorkspaceRootID: rootID,
		WorkspacePath:   dir,
		AgentType:       "implementer",
		Status:          wire.WorkerStatusRunning,
		Scope:           &wire.TaskScope{Mode: wire.TaskScopeModeRead},
	})
	testutil.FailErr(t, "enqueue first worker", err)

	// 1. Guarded removal returns root_busy with dependents_digest and keeps worker + project.
	res1 := postProjectRemovalAndWait(t, h, proj.ID, removalDigestReq{
		OperationID:      uuid.NewString(),
		RemoveExtensions: []string{},
		Force:            false,
	})
	if res1.FailureCode != string(wire.ApiErrorCodeRootBusy) || res1.DependentsDigest == "" || res1.ProjectState != "retained" {
		t.Fatalf("guarded delete result = %+v, want root_busy + non-empty dependents_digest + retained", res1)
	}
	digest1 := res1.DependentsDigest

	// 2. Forced removal without dependents_digest while dependents exist fails closed.
	resNoDigest := postProjectRemovalAndWait(t, h, proj.ID, removalDigestReq{
		OperationID:      uuid.NewString(),
		RemoveExtensions: []string{},
		Force:            true,
	})
	if resNoDigest.FailureCode != string(wire.ApiErrorCodeRootBusy) || resNoDigest.DependentsDigest != digest1 || resNoDigest.ProjectState != "retained" {
		t.Fatalf("no-digest forced delete = %+v, want root_busy + digest %q + retained", resNoDigest, digest1)
	}
	if got, ok := h.Workers.Tasks.Get("job-del-reviewed-1"); !ok || got.Status != wire.WorkerStatusRunning {
		t.Fatalf("worker job-del-reviewed-1 = %+v (ok=%v), want still running", got, ok)
	}

	// 3. A second worker arrives after review; forced delete with stale digest refuses and cancels nothing.
	_, err = h.Workers.Queue.Enqueue(ctx, wire.WorkerTask{
		Prompt:          "delete-fixture-2",
		Brief:           "delete-fixture-2",
		ID:              "job-del-added-2",
		ParentSessionID: sess.ID,
		ProjectID:       proj.ID,
		WorkspaceRootID: rootID,
		WorkspacePath:   dir,
		AgentType:       "implementer",
		Status:          wire.WorkerStatusRunning,
		Scope:           &wire.TaskScope{Mode: wire.TaskScopeModeRead},
	})
	testutil.FailErr(t, "enqueue second worker", err)

	resStale := postProjectRemovalAndWait(t, h, proj.ID, removalDigestReq{
		OperationID:      uuid.NewString(),
		RemoveExtensions: []string{},
		Force:            true,
		DependentsDigest: digest1,
	})
	if resStale.FailureCode != string(wire.ApiErrorCodeRootBusy) || resStale.DependentsDigest == "" || resStale.DependentsDigest == digest1 || resStale.ProjectState != "retained" {
		t.Fatalf("stale forced delete = %+v, want root_busy + new digest != %q + retained", resStale, digest1)
	}
	digest2 := resStale.DependentsDigest
	for _, id := range []string{"job-del-reviewed-1", "job-del-added-2"} {
		if got, ok := h.Workers.Tasks.Get(id); !ok || got.Status != wire.WorkerStatusRunning {
			t.Fatalf("worker %s = %+v (ok=%v), want still running after stale digest reject", id, got, ok)
		}
	}
	_ = OpenAPIGetJSON[wire.Project](t, base, "/v1/projects/{id}", map[string]string{"id": proj.ID}, http.StatusOK)

	// 4. Repeating with the new digest cancels both workers and deletes the project.
	resFresh := postProjectRemovalAndWait(t, h, proj.ID, removalDigestReq{
		OperationID:      uuid.NewString(),
		RemoveExtensions: []string{},
		Force:            true,
		DependentsDigest: digest2,
	})
	if resFresh.ProjectState != "deleted" || resFresh.FailureCode != "" {
		t.Fatalf("fresh forced delete = %+v, want deleted with no failure", resFresh)
	}
	for _, id := range []string{"job-del-reviewed-1", "job-del-added-2"} {
		if got, ok := h.Workers.Tasks.Get(id); !ok || got.Status != wire.WorkerStatusCanceled {
			t.Fatalf("worker %s = %+v (ok=%v), want canceled after fresh digest delete", id, got, ok)
		}
	}
}

func TestProjectDeleteDigestBindingSurvivesRestartBetweenReviewAndExecution(t *testing.T) {
	h := wiring.BuildForTest(t)
	httpSrv := httptest.NewServer(h.Server)
	t.Cleanup(httpSrv.Close)
	base := httpSrv.URL
	ctx := t.Context()

	dir := t.TempDir()
	proj := CreateAPIProjectAtPath(t, base, dir)
	rootID := proj.Roots[0].ID

	sess := OpenAPIPostJSON[wire.Session](t, base, "/v1/sessions", nil,
		`{"project_id":"`+proj.ID+`","posture":"build"}`, http.StatusAccepted)

	_, err := h.Workers.Queue.Enqueue(ctx, wire.WorkerTask{
		Prompt:          "restart-fixture-1",
		Brief:           "restart-fixture-1",
		ID:              "job-restart-1",
		ParentSessionID: sess.ID,
		ProjectID:       proj.ID,
		WorkspaceRootID: rootID,
		WorkspacePath:   dir,
		AgentType:       "implementer",
		Status:          wire.WorkerStatusRunning,
		Scope:           &wire.TaskScope{Mode: wire.TaskScopeModeRead},
	})
	testutil.FailErr(t, "enqueue worker 1", err)

	// Review before restart.
	op1 := uuid.NewString()
	res1 := postProjectRemovalAndWait(t, h, proj.ID, removalDigestReq{
		OperationID:      op1,
		RemoveExtensions: []string{},
		Force:            false,
	})
	if res1.FailureCode != string(wire.ApiErrorCodeRootBusy) || res1.DependentsDigest == "" {
		t.Fatalf("pre-restart review = %+v, want root_busy with dependents_digest", res1)
	}
	digest1 := res1.DependentsDigest

	// Simulate host restart: re-initialize the project removal owner from durable SQLite storage.
	h.Server.Admin.Project.Removal.InitProjectRemoval()

	// Stored operation still carries its dependents_digest after restart.
	getReq := AuthedRequest(t, http.MethodGet, "/v1/projects/"+proj.ID+"/removals/"+op1, nil)
	getW := httptest.NewRecorder()
	h.Server.ServeHTTP(getW, getReq)
	if getW.Code != http.StatusOK {
		t.Fatalf("GET stored removal after restart status = %d want 200; body=%s", getW.Code, getW.Body.String())
	}
	var replayed removalDigestResp
	testutil.FailErr(t, "decode replayed removal", json.Unmarshal(getW.Body.Bytes(), &replayed))
	if replayed.DependentsDigest != digest1 {
		t.Fatalf("replayed dependents_digest = %q, want %q", replayed.DependentsDigest, digest1)
	}

	// A second worker arrives after restart; forcing with pre-restart digest1 is refused.
	_, err = h.Workers.Queue.Enqueue(ctx, wire.WorkerTask{
		Prompt:          "restart-fixture-2",
		Brief:           "restart-fixture-2",
		ID:              "job-restart-2",
		ParentSessionID: sess.ID,
		ProjectID:       proj.ID,
		WorkspaceRootID: rootID,
		WorkspacePath:   dir,
		AgentType:       "implementer",
		Status:          wire.WorkerStatusRunning,
		Scope:           &wire.TaskScope{Mode: wire.TaskScopeModeRead},
	})
	testutil.FailErr(t, "enqueue worker 2", err)

	staleOp := uuid.NewString()
	resStale := postProjectRemovalAndWait(t, h, proj.ID, removalDigestReq{
		OperationID:      staleOp,
		RemoveExtensions: []string{},
		Force:            true,
		DependentsDigest: digest1,
	})
	if resStale.FailureCode != string(wire.ApiErrorCodeRootBusy) || resStale.DependentsDigest == "" || resStale.DependentsDigest == digest1 || resStale.ProjectState != "retained" {
		t.Fatalf("post-restart stale forced delete = %+v, want root_busy + new digest != %q", resStale, digest1)
	}
	digest2 := resStale.DependentsDigest
	for _, id := range []string{"job-restart-1", "job-restart-2"} {
		if got, ok := h.Workers.Tasks.Get(id); !ok || got.Status != wire.WorkerStatusRunning {
			t.Fatalf("worker %s = %+v (ok=%v), want still running after post-restart stale reject", id, got, ok)
		}
	}

	// Repeating the same stale operation_id with a different digest is rejected as idempotency_conflict.
	conflictBody, err := json.Marshal(removalDigestReq{
		OperationID:      staleOp,
		RemoveExtensions: []string{},
		Force:            true,
		DependentsDigest: digest2,
	})
	testutil.FailErr(t, "marshal conflict request", err)
	conflictReq := AuthedRequest(t, http.MethodPost, "/v1/projects/"+proj.ID+"/removals", bytes.NewReader(conflictBody))
	conflictReq.Header.Set("Content-Type", "application/json")
	conflictW := httptest.NewRecorder()
	h.Server.ServeHTTP(conflictW, conflictReq)
	if conflictW.Code != http.StatusConflict {
		t.Fatalf("conflict op id status = %d want 409; body=%s", conflictW.Code, conflictW.Body.String())
	}

	// New operation with the refreshed post-restart digest succeeds.
	resFresh := postProjectRemovalAndWait(t, h, proj.ID, removalDigestReq{
		OperationID:      uuid.NewString(),
		RemoveExtensions: []string{},
		Force:            true,
		DependentsDigest: digest2,
	})
	if resFresh.ProjectState != "deleted" || resFresh.FailureCode != "" {
		t.Fatalf("post-restart fresh forced delete = %+v, want deleted", resFresh)
	}
	for _, id := range []string{"job-restart-1", "job-restart-2"} {
		if got, ok := h.Workers.Tasks.Get(id); !ok || got.Status != wire.WorkerStatusCanceled {
			t.Fatalf("worker %s = %+v (ok=%v), want canceled after post-restart fresh delete", id, got, ok)
		}
	}
}
