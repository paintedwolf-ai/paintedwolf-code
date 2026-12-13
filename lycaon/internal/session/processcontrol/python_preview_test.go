package processcontrol_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/session/processcontrol"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

type testPreviewController struct {
	mu       sync.Mutex
	previews map[string]*pythonadmission.PreviewListener
	stopErr  error
}

func (c *testPreviewController) add(pl *pythonadmission.PreviewListener) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.previews == nil {
		c.previews = map[string]*pythonadmission.PreviewListener{}
	}
	c.previews[pl.JobID()] = pl
}

func (c *testPreviewController) ActivePythonPreviewJobsForSession(sessionID string) []pythonadmission.PreviewListenerRecord {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []pythonadmission.PreviewListenerRecord
	for id, pl := range c.previews {
		if !pl.Active() {
			delete(c.previews, id)
			continue
		}
		if rec := pl.Record(); rec.SessionID == sessionID {
			out = append(out, rec)
		}
	}
	return out
}

func (c *testPreviewController) StopPythonPreviewJobForSession(ctx context.Context, sessionID, jobID string) error {
	c.mu.Lock()
	if c.stopErr != nil {
		err := c.stopErr
		c.mu.Unlock()
		return err
	}
	pl, ok := c.previews[jobID]
	if !ok || pl == nil || pl.Record().SessionID != sessionID {
		c.mu.Unlock()
		return fmt.Errorf("%w: %q", pythonadmission.ErrPreviewJobNotFound, jobID)
	}
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return err
	}
	delete(c.previews, jobID)
	c.mu.Unlock()
	return pl.Stop(ctx)
}

func (c *testPreviewController) disposeSession(ctx context.Context, sessionID string) error {
	c.mu.Lock()
	var owned []*pythonadmission.PreviewListener
	for id, pl := range c.previews {
		if pl != nil && pl.Active() && pl.Record().SessionID == sessionID {
			delete(c.previews, id)
			owned = append(owned, pl)
		}
	}
	c.mu.Unlock()
	for _, pl := range owned {
		if err := pl.Stop(ctx); err != nil {
			return err
		}
	}
	return nil
}

func startRealPreviewListener(t *testing.T, sessionID, dir string) *pythonadmission.PreviewListener {
	t.Helper()
	store := pythondocuments.NewHostDocumentStore([]pythondocuments.HostRootConfig{{ID: "ws", Dir: dir}}, nil, nil)
	overlay := pythondocuments.NewOverlayAdapter(pythondocuments.OverlayConfig{
		ExecutionID: "exec-" + sessionID,
		Store:       store,
		Roots:       []pythondocuments.RootSpec{{ID: "ws", Label: "ws", Default: true}},
	})
	obs := pythonadmission.NewAdmissionObserver(pythonadmission.ObserverConfig{
		ExecutionID: "exec-" + sessionID,
		CallID:      "call-" + sessionID,
		Policy: func(_ context.Context, _ pythonruntime.ReachedOperation) pythonadmission.PolicyDecision {
			return pythonadmission.PolicyDecision{Kind: pythonruntime.DecisionAllow}
		},
	})
	pl, err := pythonadmission.StartPreviewListener(t.Context(), pythonadmission.PreviewConfig{
		ExecutionID: "exec-" + sessionID,
		SessionID:   sessionID,
		CallID:      "call-" + sessionID,
		Args:        []string{"--bind", "127.0.0.1", "0"},
		Workspace:   overlay,
		Observer:    obs,
		JobRegistry: pythonadmission.NewMemorySessionJobRegistry(),
	})
	testutil.FailErr(t, "start preview listener", err)
	t.Cleanup(func() { _ = pl.Stop(context.Background()) })
	return pl
}

func TestPythonPreviewSessionScopedListOutputStopAndTeardown(t *testing.T) {
	t.Parallel()
	wsDir := t.TempDir()
	testutil.FailErr(t, "write preview index.html", os.WriteFile(filepath.Join(wsDir, "index.html"), []byte("<h1>preview-owned</h1>"), 0o644))
	client := &http.Client{Timeout: 2 * time.Second}

	previews := &testPreviewController{}
	ctrl := processcontrol.New(nil, nil, nil, nil, nil)
	ctrl.SetPythonPreviews(previews)

	pl := startRealPreviewListener(t, "sess-owner", wsDir)
	previews.add(pl)
	jobID, addr := pl.JobID(), pl.Address()

	ownerList := ctrl.ListBackgroundProcesses(t.Context(), "sess-owner")
	if len(ownerList) != 1 || ownerList[0].ProcessID != jobID || !ownerList[0].Running {
		t.Fatalf("owner ListBackgroundProcesses = %+v, want %q running", ownerList, jobID)
	}
	if otherList := ctrl.ListBackgroundProcesses(t.Context(), "sess-other"); len(otherList) != 0 {
		t.Fatalf("other session saw foreign preview: %+v", otherList)
	}
	if _, err := ctrl.GetBackgroundProcessOutput(t.Context(), "sess-owner", jobID); err != nil {
		t.Fatalf("owner GetBackgroundProcessOutput failed: %v", err)
	}
	if _, err := ctrl.GetBackgroundProcessOutput(t.Context(), "sess-other", jobID); err == nil {
		t.Fatal("other session unexpectedly read foreign preview output")
	}

	if _, err := ctrl.StopBackgroundProcess("sess-other", jobID); err == nil {
		t.Fatal("expected cross-session stop to fail")
	}
	httpResp, err := client.Get("http://" + addr + "/index.html")
	testutil.FailErr(t, "GET preview after rejected cross-session stop", err)
	body, err := io.ReadAll(httpResp.Body)
	_ = httpResp.Body.Close()
	testutil.FailErr(t, "read preview body", err)
	if httpResp.StatusCode != http.StatusOK || string(body) != "<h1>preview-owned</h1>" {
		t.Fatalf("preview GET = (%d, %q)", httpResp.StatusCode, string(body))
	}

	stopRes, err := ctrl.StopBackgroundProcess("sess-owner", jobID)
	testutil.FailErr(t, "owner StopBackgroundProcess", err)
	if !stopRes.StopRequested || stopRes.Running {
		t.Fatalf("unexpected stop result: %+v", stopRes)
	}
	if after := ctrl.ListBackgroundProcesses(t.Context(), "sess-owner"); len(after) != 0 {
		t.Fatalf("preview remained listed after stop: %+v", after)
	}
	if _, err := ctrl.StopBackgroundProcess("sess-owner", jobID); err == nil {
		t.Fatal("expected repeated stop to fail")
	}
	if staleResp, getErr := client.Get("http://" + addr + "/index.html"); getErr == nil {
		_ = staleResp.Body.Close()
		t.Fatalf("expected preview listener on %s closed after stop", addr)
	}

	teardownPL := startRealPreviewListener(t, "sess-teardown", wsDir)
	keeperPL := startRealPreviewListener(t, "sess-keeper", wsDir)
	previews.add(teardownPL)
	previews.add(keeperPL)
	testutil.FailErr(t, "dispose teardown session", previews.disposeSession(t.Context(), "sess-teardown"))
	if after := ctrl.ListBackgroundProcesses(t.Context(), "sess-teardown"); len(after) != 0 {
		t.Fatalf("teardown preview remained listed: %+v", after)
	}
	if staleResp, getErr := client.Get("http://" + teardownPL.Address() + "/index.html"); getErr == nil {
		_ = staleResp.Body.Close()
		t.Fatalf("expected disposed session listener closed")
	}
	keeperResp, err := client.Get("http://" + keeperPL.Address() + "/index.html")
	testutil.FailErr(t, "GET unaffected keeper preview", err)
	_ = keeperResp.Body.Close()
	if keeperResp.StatusCode != http.StatusOK {
		t.Fatalf("keeper preview status = %d, want 200", keeperResp.StatusCode)
	}
}

func TestPythonPreviewStopPreservesOperationalErrorsAndCommandStopSchema(t *testing.T) {
	t.Parallel()

	opErr := errors.New("shutdown timed out")
	ctrl := processcontrol.New(nil, nil, nil, nil, nil)
	ctrl.SetPythonPreviews(&testPreviewController{stopErr: opErr})
	if _, err := ctrl.StopBackgroundProcess("sess-1", "preview-1"); !errors.Is(err, opErr) {
		t.Fatalf("StopBackgroundProcess err = %v, want %v", err, opErr)
	}

	wsDir := t.TempDir()
	testutil.FailErr(t, "write index.html", os.WriteFile(filepath.Join(wsDir, "index.html"), []byte("ok"), 0o644))
	previews := &testPreviewController{}
	pl := startRealPreviewListener(t, "sess-cmdstop", wsDir)
	previews.add(pl)
	jobID, addr := pl.JobID(), pl.Address()

	cfg, _, err := extpacks.LoadEffectiveToolSchemas(extpackstest.StockCatalog(t))
	testutil.FailErr(t, "load effective tool schemas", err)
	meta, ok := cfg.ToolMeta("command_stop")
	if !ok {
		t.Fatal("command_stop schema missing")
	}
	args := map[string]any{"handle": jobID}
	var tc tools.ToolContext
	tc.Identity.SessionID = "sess-cmdstop"
	if reject := tools.ValidateCallArguments("command_stop", args, meta.ArgsSchema, tc); reject != nil {
		t.Fatalf("command_stop schema rejected preview handle %q: %v", jobID, reject)
	}

	stopTool := &command.CommandStopTool{StopPythonPreview: previews.StopPythonPreviewJobForSession}
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := stopTool.Run(canceledCtx, args, tc); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled command_stop err = %v, want context.Canceled", err)
	}

	raw, err := stopTool.Run(t.Context(), args, tc)
	testutil.FailErr(t, "command_stop preview handle", err)
	var decoded struct {
		Handle        string `json:"handle"`
		StopRequested bool   `json:"stop_requested"`
		Running       bool   `json:"running"`
	}
	testutil.FailErr(t, "decode command_stop result", json.Unmarshal([]byte(raw), &decoded))
	if decoded.Handle != jobID || !decoded.StopRequested || decoded.Running {
		t.Fatalf("unexpected command_stop result: %+v", decoded)
	}
	client := &http.Client{Timeout: 2 * time.Second}
	if staleResp, getErr := client.Get("http://" + addr + "/index.html"); getErr == nil {
		_ = staleResp.Body.Close()
		t.Fatalf("expected preview listener on %s closed after command_stop", addr)
	}
}
