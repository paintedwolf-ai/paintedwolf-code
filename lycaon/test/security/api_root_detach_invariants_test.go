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

	"github.com/lycaon/lycaon/internal/api/contractfixture"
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

	// A forced removal ends only work that the caller has seen named.
	missing, err := contractfixture.SettleRemoval(t.Context(), h.Server, project.ID, wire.ProjectRemovalRequest{RootID: rootID, Force: true})
	testutil.FailErr(t, "force without digest", err)
	if missing.RootState != "retained" || missing.FailureCode != string(wire.ApiErrorCodeRootBusy) || missing.DependentsDigest == "" {
		t.Fatalf("force without digest = %+v", missing)
	}
	if removal := contractfixture.RemoveRoot(t, h.Server, project.ID, rootID, true); removal.RootState != "removed" {
		t.Fatalf("force detach = %+v", removal)
	}

	got, ok := h.Workers.Tasks.Get("job-detach-i13")
	if !ok {
		t.Fatal("worker job missing")
	}
	if got.Status != wire.WorkerStatusCanceled {
		t.Fatalf("worker status = %q want canceled", got.Status)
	}
	inFlight, err := h.Workers.Tasks.List(ctx, project.ID, wire.WorkerStatusUnsettledValues()...)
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

// A folder stays, and the refusal counts the worker, until the worker has
// settled. A forced detach stops it first.
func TestDetachHeedsEveryUnsettledWorker(t *testing.T) {
	h := wiring.BuildForTest(t)
	httpSrv := httptest.NewServer(h.Server)
	t.Cleanup(httpSrv.Close)

	for _, status := range wire.AllWorkerStatusValues() {
		t.Run(string(status), func(t *testing.T) {
			dir := t.TempDir()
			project := CreateAPIProjectAtPath(t, httpSrv.URL, dir)
			sess := OpenAPIPostJSON[wire.Session](t, httpSrv.URL, "/v1/sessions", nil,
				`{"project_id":"`+project.ID+`","posture":"build"}`, http.StatusAccepted)
			jobID := "job-" + string(status)
			task := wire.WorkerTask{
				Prompt:          "fixture",
				Brief:           "fixture",
				ID:              jobID,
				ParentSessionID: sess.ID,
				ProjectID:       project.ID,
				WorkspaceRootID: project.Roots[0].ID,
				WorkspacePath:   dir,
				AgentType:       "implementer",
				Status:          status,
			}
			if status == wire.WorkerStatusHeld {
				task.HoldReason = "pause"
			}
			_, err := h.Workers.Queue.Enqueue(t.Context(), task)
			testutil.FailErr(t, "enqueue", err)
			detach := func(force bool) wire.ProjectRemovalResult {
				return contractfixture.RemoveRoot(t, h.Server, project.ID, project.Roots[0].ID, force)
			}
			requireStatus := func(want wire.WorkerStatus) {
				t.Helper()
				if got, ok := h.Workers.Tasks.Get(jobID); !ok || got.Status != want {
					t.Errorf("worker = %q, found %v; want %q", got.Status, ok, want)
				}
			}

			guarded := detach(false)
			requireStatus(status)
			if !status.IsUnsettled() {
				if guarded.RootState != "removed" {
					t.Fatalf("removal = %+v; want the folder detached", guarded)
				}
				return
			}
			if guarded.RootState != "retained" || guarded.FailureCode != "root_busy" || guarded.Workers != 1 {
				t.Errorf("removal = %+v; want root_busy that counts the worker", guarded)
			}
			if forced := detach(true); forced.RootState != "removed" {
				t.Fatalf("forced removal = %+v", forced)
			}
			requireStatus(wire.WorkerStatusCanceled)
		})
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

	// An unforced detach is refused as root_busy even with no busy turn, worker, or overlay.
	guarded := contractfixture.RemoveRoot(t, h.Server, project.ID, rootAID, false)
	if guarded.RootState != "retained" || guarded.FailureCode != "root_busy" || len(guarded.BackgroundProcesses) != 2 {
		t.Fatalf("guarded detach = %+v; want the folder kept and its two commands named", guarded)
	}

	// Forced detach stops background commands under rootA in both idle and archived chats while preserving rootB.
	if forced := contractfixture.RemoveRoot(t, h.Server, project.ID, rootAID, true); forced.RootState != "removed" {
		t.Fatalf("forced detach = %+v", forced)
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

	// Guarded removal returns root_busy with a canonical dependents_digest.
	guarded := contractfixture.RemoveRoot(t, h.Server, project.ID, rootID, false)
	digest1 := guarded.DependentsDigest
	if guarded.RootState != "retained" || guarded.FailureCode != "root_busy" || digest1 == "" {
		t.Fatalf("first root_busy = %+v want retained, failure_code=root_busy and non-empty dependents_digest", guarded)
	}

	// Empty dependents_digest field is rejected as 400 before any side effect.
	emptyBody := `{"operation_id":"11111111-1111-4111-8111-111111111111","root_id":"` + rootID + `","assessment_token":"","remove_extensions":[],"force":true,"dependents_digest":""}`
	emptyReq := AuthedRequest(t, http.MethodPost, "/v1/projects/"+project.ID+"/removals", strings.NewReader(emptyBody))
	emptyReq.Header.Set("Content-Type", "application/json")
	emptyW := httptest.NewRecorder()
	h.Server.ServeHTTP(emptyW, emptyReq)
	if emptyW.Code != http.StatusBadRequest {
		t.Fatalf("empty dependents_digest status = %d want 400; body=%s", emptyW.Code, emptyW.Body.String())
	}

	// Forced removal without dependents_digest while dependents exist fails closed with root_busy.
	noDigest, err := contractfixture.SettleRemoval(ctx, h.Server, project.ID, wire.ProjectRemovalRequest{RootID: rootID, Force: true})
	testutil.FailErr(t, "removal without a digest", err)
	if noDigest.RootState != "retained" || noDigest.FailureCode != "root_busy" || noDigest.DependentsDigest != digest1 {
		t.Fatalf("no-digest forced removal = %+v want retained and root_busy", noDigest)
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

	// Stale digest must fail closed with root_busy and zero cancellations or detach.
	stale, err := contractfixture.SettleRemoval(ctx, h.Server, project.ID, wire.ProjectRemovalRequest{
		RootID: rootID, Force: true, DependentsDigest: digest1,
	})
	testutil.FailErr(t, "stale digest removal", err)
	digest2 := stale.DependentsDigest
	if stale.RootState != "retained" || stale.FailureCode != "root_busy" || digest2 == "" || digest2 == digest1 {
		t.Fatalf("refreshed root_busy = %+v want retained, root_busy, and new dependents_digest != %q", stale, digest1)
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
	fresh, err := contractfixture.SettleRemoval(ctx, h.Server, project.ID, wire.ProjectRemovalRequest{
		RootID: rootID, Force: true, DependentsDigest: digest2,
	})
	testutil.FailErr(t, "fresh digest removal", err)
	if fresh.RootState != "removed" {
		t.Fatalf("fresh digest force detach = %+v want removed", fresh)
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
