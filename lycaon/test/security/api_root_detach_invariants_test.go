package security

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// I13: after forced detach, no in-flight sandbox-bound artifact references the removed root.
func TestI13ForcedDetachLeavesNoRootDependents(t *testing.T) {
	h := wiring.BuildForTest(t)
	httpSrv := httptest.NewServer(h.Server)
	t.Cleanup(httpSrv.Close)
	base := httpSrv.URL
	ctx := t.Context()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "note.txt"), []byte("x"), 0o600); err != nil {
		testutil.FailErr(t, "write fixture", err)
	}

	project := CreateAPIProjectAtPath(t, base, dir)
	rootID := project.Roots[0].ID

	sess := OpenAPIPostJSON[wire.Session](t, base, "/v1/sessions", nil,
		`{"project_id":"`+project.ID+`","posture":"build"}`, http.StatusAccepted)

	_, err := h.Workers.Queue.Enqueue(ctx, wire.WorkerTask{
		Prompt:          "fixture",
		Brief:           "fixture",
		ID:              "job-detach-i13",
		ParentSessionID: sess.ID,
		ProjectID:       project.ID,
		WorkspaceRootID: rootID,
		WorkspacePath:   dir,
		AgentType:       "implementer",
		Status:          wire.WorkerStatusRunning,
		Scope:           &wire.TaskScope{Mode: wire.TaskScopeModeRead},
	})
	testutil.FailErr(t, "enqueue worker", err)

	// Forced detach without dependents_digest while dependents exist must fail closed.
	missingDigestReq := AuthedRequest(t, http.MethodDelete, "/v1/projects/"+project.ID+"/roots/"+rootID+"?force=true", nil)
	missingDigestW := httptest.NewRecorder()
	h.Server.ServeHTTP(missingDigestW, missingDigestReq)
	if missingDigestW.Code != http.StatusConflict {
		t.Fatalf("force detach without digest status = %d want 409; body = %s", missingDigestW.Code, missingDigestW.Body.String())
	}
	var busy wire.ErrorResponse
	testutil.FailErr(t, "decode root_busy", json.Unmarshal(missingDigestW.Body.Bytes(), &busy))
	digest, _ := busy.Details["dependents_digest"].(string)
	if digest == "" {
		t.Fatalf("missing dependents_digest in %+v", busy)
	}

	req := AuthedRequest(t, http.MethodDelete, "/v1/projects/"+project.ID+"/roots/"+rootID+"?force=true&dependents_digest="+digest, nil)
	w := httptest.NewRecorder()
	h.Server.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("force detach status = %d body = %s", w.Code, w.Body.String())
	}

	got, ok := h.Workers.Tasks.Get("job-detach-i13")
	if !ok {
		t.Fatal("worker job missing")
	}
	if got.Status != wire.WorkerStatusCanceled {
		t.Fatalf("worker status = %q want canceled", got.Status)
	}
	inFlight, err := h.Workers.Tasks.List(ctx, project.ID, wire.WorkerStatusPending, wire.WorkerStatusRunning, wire.WorkerStatusHeld)
	testutil.FailErr(t, "list in-flight workers", err)
	if len(inFlight) != 0 {
		t.Fatalf("in-flight workers after force detach = %+v want none", inFlight)
	}
	updated := OpenAPIGetJSON[wire.Project](t, base, "/v1/projects/{id}",
		map[string]string{"id": project.ID}, http.StatusOK)
	if len(updated.Roots) != 0 {
		t.Fatalf("roots = %d want 0 after detach", len(updated.Roots))
	}
}

func TestGuardedDetachReturnsRootBusy(t *testing.T) {
	h := wiring.BuildForTest(t)
	httpSrv := httptest.NewServer(h.Server)
	t.Cleanup(httpSrv.Close)
	base := httpSrv.URL
	ctx := t.Context()

	dir := t.TempDir()
	project := CreateAPIProjectAtPath(t, base, dir)
	rootID := project.Roots[0].ID

	sess := OpenAPIPostJSON[wire.Session](t, base, "/v1/sessions", nil,
		`{"project_id":"`+project.ID+`","posture":"build"}`, http.StatusAccepted)

	_, err := h.Workers.Queue.Enqueue(ctx, wire.WorkerTask{
		Prompt:          "fixture",
		Brief:           "fixture",
		ID:              "job-busy",
		ParentSessionID: sess.ID,
		ProjectID:       project.ID,
		WorkspaceRootID: rootID,
		WorkspacePath:   dir,
		AgentType:       "implementer",
		Status:          wire.WorkerStatusRunning,
	})
	testutil.FailErr(t, "enqueue", err)

	req := AuthedRequest(t, http.MethodDelete, "/v1/projects/"+project.ID+"/roots/"+rootID, nil)
	w := httptest.NewRecorder()
	h.Server.ServeHTTP(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d want 409; body=%s", w.Code, w.Body.String())
	}
	var body struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		testutil.FailErr(t, "decode body", err)
	}
	if body.Code != "root_busy" {
		t.Fatalf("code = %q want root_busy", body.Code)
	}
	got, ok := h.Workers.Tasks.Get("job-busy")
	if !ok || got.Status != wire.WorkerStatusRunning {
		t.Fatal("guarded detach must not cancel running worker")
	}
}

func TestRootDetachDirectAPIStopsIdleAndArchivedBackgroundCommandsUnderDetachedRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sleep fixture is unix-oriented")
	}
	h := wiring.BuildForTest(t)
	httpSrv := httptest.NewServer(h.Server)
	t.Cleanup(httpSrv.Close)
	base := httpSrv.URL
	ctx := t.Context()

	rootADir := t.TempDir()
	nestedADir := filepath.Join(rootADir, "nested")
	testutil.FailErr(t, "mkdir nestedA", os.MkdirAll(nestedADir, 0o755))
	rootBDir := t.TempDir()

	project := CreateAPIProjectAtPath(t, base, rootADir)
	rootAID := project.Roots[0].ID

	attachReq := AuthedRequest(t, http.MethodPost, "/v1/projects/"+project.ID+"/roots",
		strings.NewReader(`{"path":`+strconvQuote(rootBDir)+`,"label":"secondary"}`))
	attachReq.Header.Set("Content-Type", "application/json")
	attachW := httptest.NewRecorder()
	h.Server.ServeHTTP(attachW, attachReq)
	if attachW.Code != http.StatusCreated {
		t.Fatalf("attach second root status = %d body = %s", attachW.Code, attachW.Body.String())
	}

	idleSess := OpenAPIPostJSON[wire.Session](t, base, "/v1/sessions", nil,
		`{"project_id":"`+project.ID+`","posture":"build"}`, http.StatusAccepted)
	archivedSess := OpenAPIPostJSON[wire.Session](t, base, "/v1/sessions", nil,
		`{"project_id":"`+project.ID+`","posture":"build"}`, http.StatusAccepted)
	now := time.Now().UTC()
	testutil.FailErr(t, "archive session", h.Store.Sessions.UpdateSession(ctx, archivedSess.ID, func(s *wire.Session) {
		s.ArchivedAt = &now
	}))

	runner := hostcmd.NewRunner()
	bg := h.Sessions.Manager.Processes.Background
	idleHandleA, err := bg.StartPipeline(ctx, bgprocess.PipelineSpec{
		SessionID: idleSess.ID, ProjectID: project.ID, Runner: runner, Mode: bgprocess.JobModeBackground,
		Request: hostcmd.Request{
			Launch:     exec.HostLaunch("api idle rootA server"),
			ProjectDir: nestedADir,
			Stages:     []exec.Stage{{Name: "sleep", Args: []string{"30"}}},
		},
	})
	testutil.FailErr(t, "start idleHandleA", err)

	archivedHandleA, err := bg.StartPipeline(ctx, bgprocess.PipelineSpec{
		SessionID: archivedSess.ID, ProjectID: project.ID, Runner: runner, Mode: bgprocess.JobModeBackground,
		Request: hostcmd.Request{
			Launch:     exec.HostLaunch("api archived rootA server"),
			ProjectDir: rootADir,
			Stages:     []exec.Stage{{Name: "sleep", Args: []string{"29"}}},
		},
	})
	testutil.FailErr(t, "start archivedHandleA", err)

	idleHandleB, err := bg.StartPipeline(ctx, bgprocess.PipelineSpec{
		SessionID: idleSess.ID, ProjectID: project.ID, Runner: runner, Mode: bgprocess.JobModeBackground,
		Request: hostcmd.Request{
			Launch:     exec.HostLaunch("api idle rootB server"),
			ProjectDir: rootBDir,
			Stages:     []exec.Stage{{Name: "sleep", Args: []string{"28"}}},
		},
	})
	testutil.FailErr(t, "start idleHandleB", err)

	// Guarded detach without ?force=true returns 409 root_busy even with no busy turn, worker, or overlay.
	guardedReq := AuthedRequest(t, http.MethodDelete, "/v1/projects/"+project.ID+"/roots/"+rootAID, nil)
	guardedW := httptest.NewRecorder()
	h.Server.ServeHTTP(guardedW, guardedReq)
	if guardedW.Code != http.StatusConflict {
		t.Fatalf("guarded detach status = %d want 409; body=%s", guardedW.Code, guardedW.Body.String())
	}
	var guardedBusy wire.ErrorResponse
	testutil.FailErr(t, "decode guarded root_busy", json.Unmarshal(guardedW.Body.Bytes(), &guardedBusy))
	guardedDigest, _ := guardedBusy.Details["dependents_digest"].(string)
	if guardedDigest == "" {
		t.Fatalf("guarded root_busy missing dependents_digest: %+v", guardedBusy)
	}

	// Forced detach with the reviewed digest stops background commands under
	// rootA in both idle and archived chats while preserving rootB.
	forceReq := AuthedRequest(t, http.MethodDelete, "/v1/projects/"+project.ID+"/roots/"+rootAID+"?force=true&dependents_digest="+guardedDigest, nil)
	forceW := httptest.NewRecorder()
	h.Server.ServeHTTP(forceW, forceReq)
	if forceW.Code != http.StatusNoContent {
		t.Fatalf("forced detach status = %d want 204; body=%s", forceW.Code, forceW.Body.String())
	}

	for _, item := range []struct {
		sess   string
		handle string
	}{
		{idleSess.ID, idleHandleA},
		{archivedSess.ID, archivedHandleA},
	} {
		snap, err := bg.Snapshot(ctx, item.sess, item.handle, 0)
		testutil.FailErr(t, "snapshot "+item.handle, err)
		if !snap.HasExit || snap.TerminationReason != bgprocess.TerminationRootDetached {
			t.Fatalf("handle %s after forced detach = (hasExit=%v, reason=%q), want (true, root_detached)", item.handle, snap.HasExit, snap.TerminationReason)
		}
	}

	snapB, err := bg.Snapshot(ctx, idleSess.ID, idleHandleB, 0)
	testutil.FailErr(t, "snapshot idleHandleB", err)
	if snapB.HasExit {
		t.Fatal("expected background server under rootB to keep running after detaching rootA")
	}
}

func strconvQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestForcedDetachDigestBindingRejectsChangedDependentsBeforeSideEffects(t *testing.T) {
	h := wiring.BuildForTest(t)
	httpSrv := httptest.NewServer(h.Server)
	t.Cleanup(httpSrv.Close)
	base := httpSrv.URL
	ctx := t.Context()

	dir := t.TempDir()
	project := CreateAPIProjectAtPath(t, base, dir)
	rootID := project.Roots[0].ID

	sess := OpenAPIPostJSON[wire.Session](t, base, "/v1/sessions", nil,
		`{"project_id":"`+project.ID+`","posture":"build"}`, http.StatusAccepted)

	_, err := h.Workers.Queue.Enqueue(ctx, wire.WorkerTask{
		Prompt:          "fixture-1",
		Brief:           "fixture-1",
		ID:              "job-reviewed-1",
		ParentSessionID: sess.ID,
		ProjectID:       project.ID,
		WorkspaceRootID: rootID,
		WorkspacePath:   dir,
		AgentType:       "implementer",
		Status:          wire.WorkerStatusRunning,
		Scope:           &wire.TaskScope{Mode: wire.TaskScopeModeRead},
	})
	testutil.FailErr(t, "enqueue reviewed worker", err)

	// Guarded detach returns 409 root_busy with a canonical dependents_digest.
	guardedReq := AuthedRequest(t, http.MethodDelete, "/v1/projects/"+project.ID+"/roots/"+rootID, nil)
	guardedW := httptest.NewRecorder()
	h.Server.ServeHTTP(guardedW, guardedReq)
	if guardedW.Code != http.StatusConflict {
		t.Fatalf("guarded detach status = %d want 409; body=%s", guardedW.Code, guardedW.Body.String())
	}
	var busy1 struct {
		Code    string         `json:"code"`
		Details map[string]any `json:"details"`
	}
	testutil.FailErr(t, "decode first root_busy", json.Unmarshal(guardedW.Body.Bytes(), &busy1))
	digest1, _ := busy1.Details["dependents_digest"].(string)
	if busy1.Code != "root_busy" || digest1 == "" {
		t.Fatalf("first root_busy = %+v want code=root_busy and non-empty dependents_digest", busy1)
	}

	// Empty dependents_digest query parameter is rejected as 400 before any side effect.
	emptyReq := AuthedRequest(t, http.MethodDelete, "/v1/projects/"+project.ID+"/roots/"+rootID+"?force=true&dependents_digest=", nil)
	emptyW := httptest.NewRecorder()
	h.Server.ServeHTTP(emptyW, emptyReq)
	if emptyW.Code != http.StatusBadRequest {
		t.Fatalf("empty dependents_digest status = %d want 400; body=%s", emptyW.Code, emptyW.Body.String())
	}

	// Forced detach without dependents_digest while dependents exist fails closed with 409 root_busy.
	noDigestReq := AuthedRequest(t, http.MethodDelete, "/v1/projects/"+project.ID+"/roots/"+rootID+"?force=true", nil)
	noDigestW := httptest.NewRecorder()
	h.Server.ServeHTTP(noDigestW, noDigestReq)
	if noDigestW.Code != http.StatusConflict {
		t.Fatalf("no-digest force detach status = %d want 409; body=%s", noDigestW.Code, noDigestW.Body.String())
	}
	if got, ok := h.Workers.Tasks.Get("job-reviewed-1"); !ok || got.Status != wire.WorkerStatusRunning {
		t.Fatalf("worker job-reviewed-1 status = %+v (ok=%v), want still running after no-digest force reject", got, ok)
	}

	// A new dependent arrives after review and before forced admission.
	_, err = h.Workers.Queue.Enqueue(ctx, wire.WorkerTask{
		Prompt:          "fixture-2",
		Brief:           "fixture-2",
		ID:              "job-added-2",
		ParentSessionID: sess.ID,
		ProjectID:       project.ID,
		WorkspaceRootID: rootID,
		WorkspacePath:   dir,
		AgentType:       "implementer",
		Status:          wire.WorkerStatusRunning,
		Scope:           &wire.TaskScope{Mode: wire.TaskScopeModeRead},
	})
	testutil.FailErr(t, "enqueue second worker", err)

	// Stale digest must fail closed with 409 root_busy and zero cancellations or detach.
	staleReq := AuthedRequest(t, http.MethodDelete, "/v1/projects/"+project.ID+"/roots/"+rootID+"?force=true&dependents_digest="+digest1, nil)
	staleW := httptest.NewRecorder()
	h.Server.ServeHTTP(staleW, staleReq)
	if staleW.Code != http.StatusConflict {
		t.Fatalf("stale digest force detach status = %d want 409; body=%s", staleW.Code, staleW.Body.String())
	}
	var busy2 struct {
		Code    string         `json:"code"`
		Details map[string]any `json:"details"`
	}
	testutil.FailErr(t, "decode refreshed root_busy", json.Unmarshal(staleW.Body.Bytes(), &busy2))
	digest2, _ := busy2.Details["dependents_digest"].(string)
	if busy2.Code != "root_busy" || digest2 == "" || digest2 == digest1 {
		t.Fatalf("refreshed root_busy = %+v want new dependents_digest != %q", busy2, digest1)
	}
	for _, id := range []string{"job-reviewed-1", "job-added-2"} {
		got, ok := h.Workers.Tasks.Get(id)
		if !ok || got.Status != wire.WorkerStatusRunning {
			t.Fatalf("worker %s status = %+v (ok=%v), want still running after stale digest reject", id, got, ok)
		}
	}
	stillAttached := OpenAPIGetJSON[wire.Project](t, base, "/v1/projects/{id}",
		map[string]string{"id": project.ID}, http.StatusOK)
	if len(stillAttached.Roots) != 1 {
		t.Fatalf("roots = %d want 1 after stale digest reject", len(stillAttached.Roots))
	}

	// Re-submitting with the refreshed digest succeeds and cancels both reviewed workers.
	freshReq := AuthedRequest(t, http.MethodDelete, "/v1/projects/"+project.ID+"/roots/"+rootID+"?force=true&dependents_digest="+digest2, nil)
	freshW := httptest.NewRecorder()
	h.Server.ServeHTTP(freshW, freshReq)
	if freshW.Code != http.StatusNoContent {
		t.Fatalf("fresh digest force detach status = %d want 204; body=%s", freshW.Code, freshW.Body.String())
	}
	for _, id := range []string{"job-reviewed-1", "job-added-2"} {
		got, ok := h.Workers.Tasks.Get(id)
		if !ok || got.Status != wire.WorkerStatusCanceled {
			t.Fatalf("worker %s status = %+v (ok=%v), want canceled after fresh digest force detach", id, got, ok)
		}
	}
	detached := OpenAPIGetJSON[wire.Project](t, base, "/v1/projects/{id}",
		map[string]string{"id": project.ID}, http.StatusOK)
	if len(detached.Roots) != 0 {
		t.Fatalf("roots = %d want 0 after fresh digest force detach", len(detached.Roots))
	}
}
