package security

import (
	"encoding/json"
	"fmt"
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
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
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

	req := AuthedRequest(t, http.MethodDelete, "/v1/projects/"+project.ID+"/roots/"+rootID+"?force=true", nil)
	w := httptest.NewRecorder()
	h.Server.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("force detach status = %d body = %s", w.Code, w.Body.String())
	}

	got, ok := h.Workers.Queue.Get("job-detach-i13")
	if !ok {
		t.Fatal("worker job missing")
	}
	if got.Status != wire.WorkerStatusCanceled {
		t.Fatalf("worker status = %q want canceled", got.Status)
	}
	inFlight, err := h.Workers.Queue.List(ctx, project.ID, wire.WorkerStatusUnsettledValues()...)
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

// A folder stays, and the refusal names the worker, until the worker has
// settled. A forced detach stops it first.
func TestDetachHeedsEveryUnsettledWorker(t *testing.T) {
	h := wiring.BuildForTest(t)
	httpSrv := httptest.NewServer(h.Server)
	t.Cleanup(httpSrv.Close)

	for _, status := range wire.AllWorkerStatusValues() {
		t.Run(string(status), func(t *testing.T) {
			dir := t.TempDir()
			project := CreateAPIProjectAtPath(t, httpSrv.URL, dir)
			rootPath := "/v1/projects/" + project.ID + "/roots/" + project.Roots[0].ID
			sess := OpenAPIPostJSON[wire.Session](t, httpSrv.URL, "/v1/sessions", nil,
				`{"project_id":"`+project.ID+`","posture":"build"}`, http.StatusAccepted)
			jobID := "job-" + string(status)
			_, err := h.Workers.Queue.Enqueue(t.Context(), wire.WorkerTask{
				Prompt:          "fixture",
				Brief:           "fixture",
				ID:              jobID,
				ParentSessionID: sess.ID,
				ProjectID:       project.ID,
				WorkspaceRootID: project.Roots[0].ID,
				WorkspacePath:   dir,
				AgentType:       "implementer",
				Status:          status,
			})
			testutil.FailErr(t, "enqueue", err)
			detach := func(query string) *httptest.ResponseRecorder {
				w := httptest.NewRecorder()
				h.Server.ServeHTTP(w, AuthedRequest(t, http.MethodDelete, rootPath+query, nil))
				return w
			}
			requireStatus := func(want wire.WorkerStatus) {
				t.Helper()
				if got, ok := h.Workers.Queue.Get(jobID); !ok || got.Status != want {
					t.Errorf("worker = %q, found %v; want %q", got.Status, ok, want)
				}
			}

			guarded := detach("")
			requireStatus(status)
			if !status.IsUnsettled() {
				if guarded.Code != http.StatusNoContent {
					t.Fatalf("status = %d body = %s; want the folder detached", guarded.Code, guarded.Body.String())
				}
				return
			}
			var body struct {
				Code    string `json:"code"`
				Details struct {
					Workers []struct {
						JobID string `json:"job_id"`
					} `json:"workers"`
				} `json:"details"`
			}
			if guarded.Code == http.StatusConflict {
				testutil.FailErr(t, "decode body", json.Unmarshal(guarded.Body.Bytes(), &body))
			}
			if body.Code != "root_busy" || len(body.Details.Workers) != 1 || body.Details.Workers[0].JobID != jobID {
				t.Errorf("status = %d body = %s; want root_busy that names the worker", guarded.Code, guarded.Body.String())
			}
			if forced := detach("?force=true"); forced.Code != http.StatusNoContent {
				t.Fatalf("forced status = %d body = %s", forced.Code, forced.Body.String())
			}
			requireStatus(wire.WorkerStatusCanceled)
		})
	}
}

// A folder stays until the changes workers made to it have landed or been given
// up, however the worker ended and with other folders in the project or without.
// A forced detach gives up the ones no merge holds and otherwise names them.
func TestDetachHeedsEveryUnsettledWorkersChange(t *testing.T) {
	h := wiring.BuildForTest(t)
	httpSrv := httptest.NewServer(h.Server)
	t.Cleanup(httpSrv.Close)
	jobs := worker.NewSQLStore(h.Store.DB())
	detach := func(t *testing.T, path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.Server.ServeHTTP(w, AuthedRequest(t, http.MethodDelete, path, nil))
		return w
	}

	type detachCase struct {
		status  wire.WorkerStatus
		folders int
	}
	var detachCases []detachCase
	for _, status := range wire.WorkerStatusTerminalValues() {
		detachCases = append(detachCases, detachCase{status, 1}, detachCase{status, 2})
	}
	for _, merge := range wire.AllWorkerMergeStatusValues() {
		for _, tc := range detachCases {
			t.Run(fmt.Sprintf("%s/%s/%d", merge, tc.status, tc.folders), func(t *testing.T) {
				dir := t.TempDir()
				project := CreateAPIProjectAtPath(t, httpSrv.URL, dir)
				for range tc.folders - 1 {
					req := AuthedRequest(t, http.MethodPost, "/v1/projects/"+project.ID+"/roots",
						strings.NewReader(`{"path":`+strconvQuote(t.TempDir())+`,"label":"other"}`))
					req.Header.Set("Content-Type", "application/json")
					w := httptest.NewRecorder()
					h.Server.ServeHTTP(w, req)
					if w.Code != http.StatusCreated {
						t.Fatalf("attach status = %d body = %s", w.Code, w.Body.String())
					}
				}
				rootPath := "/v1/projects/" + project.ID + "/roots/" + project.Roots[0].ID
				sess, err := h.Store.Sessions.Create(t.Context(), wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, project.ID)
				testutil.FailErr(t, "create session", err)
				jobID := fmt.Sprintf("job-%s-%s-%d", merge, tc.status, tc.folders)
				_, err = h.Workers.Queue.Enqueue(t.Context(), wire.WorkerTask{
					Prompt:          "fixture",
					Brief:           "fixture",
					ID:              jobID,
					ParentSessionID: sess.ID,
					ProjectID:       project.ID,
					WorkspaceRootID: project.Roots[0].ID,
					WorkspacePath:   dir,
					AgentType:       "implementer",
					Scope:           &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"note.txt"}},
					Status:          tc.status,
				})
				testutil.FailErr(t, "enqueue", err)
				bound, err := jobs.SetWorkerWorkspace(t.Context(), jobID, filepath.Join(testbaseline.DataDir(t, h.Store.DB()), "worker-branches", jobID),
					testbaseline.Durable(t, "root", h.Store.DB(), jobID, dir))
				if err != nil || !bound {
					t.Fatalf("bind the worker's workspace = %v, %v", bound, err)
				}
				testutil.FailErr(t, "set merge status", jobs.SetMergeStatus(t.Context(), jobID, merge))

				guarded := detach(t, rootPath)
				if !merge.IsInFlight() {
					if guarded.Code != http.StatusNoContent {
						t.Fatalf("status = %d body = %s; want the folder detached", guarded.Code, guarded.Body.String())
					}
					return
				}
				var body struct {
					Code    string `json:"code"`
					Details struct {
						Overlays []struct {
							JobID string `json:"job_id"`
						} `json:"overlays"`
					} `json:"details"`
				}
				if guarded.Code == http.StatusConflict {
					testutil.FailErr(t, "decode body", json.Unmarshal(guarded.Body.Bytes(), &body))
				}
				if body.Code != "root_busy" || len(body.Details.Overlays) != 1 || body.Details.Overlays[0].JobID != jobID {
					t.Errorf("status = %d body = %s; want root_busy that names the change", guarded.Code, guarded.Body.String())
				}
				wantCode, want := http.StatusNoContent, wire.WorkerMergeStatusRejected
				if !merge.IsUnclaimed() {
					wantCode, want = http.StatusConflict, merge
				}
				forced := detach(t, rootPath+"?force=true")
				if forced.Code != wantCode {
					t.Fatalf("forced status = %d body = %s; want %d", forced.Code, forced.Body.String(), wantCode)
				}
				if wantCode == http.StatusConflict && !strings.Contains(forced.Body.String(), jobID) {
					t.Errorf("body = %s; want the change that is left", forced.Body.String())
				}
				if got, ok := h.Workers.Queue.Get(jobID); !ok || got.MergeStatus != want {
					t.Errorf("change after a forced detach = %+v, found %v; want %q", got, ok, want)
				}
				kept := OpenAPIGetJSON[wire.Project](t, httpSrv.URL, "/v1/projects/{id}", map[string]string{"id": project.ID}, http.StatusOK)
				wantFolders := tc.folders
				if wantCode == http.StatusNoContent {
					wantFolders--
				}
				if len(kept.Roots) != wantFolders {
					t.Errorf("folders = %d; want %d", len(kept.Roots), wantFolders)
				}
			})
		}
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

	// Forced detach stops background commands under rootA in both idle and archived chats while preserving rootB.
	forceReq := AuthedRequest(t, http.MethodDelete, "/v1/projects/"+project.ID+"/roots/"+rootAID+"?force=true", nil)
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
