package processcontrol_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/session/processcontrol"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/toolhost/configlayout"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
)

func startPreviewForSession(t *testing.T, svc *portablepython.Service, sessionID, dir string) (string, string) {
	t.Helper()
	resp, err := svc.Execute(t.Context(), portablepython.ToolRequest{
		SessionID: sessionID,
		CallID:    "call-" + sessionID,
		Mode:      pythonruntime.ModeModule,
		Module:    "http.server",
		Args:      []string{"--bind", "127.0.0.1", "0"},
		Roots:     []pythondocuments.HostRootConfig{{ID: "ws", Dir: dir}},
		RootSpecs: []pythondocuments.RootSpec{{ID: "ws", Label: "ws", Default: true}},
	})
	testutil.FailErr(t, "start python preview listener", err)
	if !resp.CleanCompletion || resp.PreviewRecord == nil || !resp.PreviewRecord.Active {
		t.Fatalf("expected active preview listener, got %+v", resp)
	}
	return resp.PreviewRecord.JobID, resp.PreviewRecord.Address
}

func TestPythonPreviewSessionScopedListOutputStopAndTeardown(t *testing.T) {
	wsDir := t.TempDir()
	testutil.FailErr(t, "write preview index.html", os.WriteFile(filepath.Join(wsDir, "index.html"), []byte("<h1>preview-owned</h1>"), 0o644))

	svc, err := portablepython.NewService(t.Context(), portablepython.ServiceConfig{
		AllowMissingRuntime: true,
	})
	testutil.FailErr(t, "new portablepython service", err)
	t.Cleanup(func() { _ = svc.Close(context.Background()) })

	hostRT, err := toolhost.NewRuntime(toolhost.RuntimeConfig{
		ConfigRoot: configlayout.FindModuleRoot(),
		Catalog:    extpackstest.StockCatalog(t),
	})
	testutil.FailErr(t, "new toolhost runtime", err)
	hostRT.Commands.SetPortablePython(svc)

	ctrl := processcontrol.New(nil, nil, nil, nil, nil)
	ctrl.SetPythonPreviews(hostRT.Commands)

	jobID, addr := startPreviewForSession(t, svc, "sess-owner", wsDir)

	// Owning session lists and reads preview; other session sees nothing.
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

	// Cross-session stop fails closed without closing the listener.
	if _, err := ctrl.StopBackgroundProcess("sess-other", jobID); err == nil {
		t.Fatal("expected cross-session stop to fail")
	}
	httpResp, err := http.Get("http://" + addr + "/index.html")
	testutil.FailErr(t, "GET preview after rejected cross-session stop", err)
	body, err := io.ReadAll(httpResp.Body)
	_ = httpResp.Body.Close()
	testutil.FailErr(t, "read preview body", err)
	if httpResp.StatusCode != http.StatusOK || string(body) != "<h1>preview-owned</h1>" {
		t.Fatalf("preview GET = (%d, %q)", httpResp.StatusCode, string(body))
	}

	// Owning session stop closes listener, removes from list, and rejects repeat stop.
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
	if staleResp, getErr := http.Get("http://" + addr + "/index.html"); getErr == nil {
		_ = staleResp.Body.Close()
		t.Fatalf("expected preview listener on %s closed after stop", addr)
	}

	// Session disposal tears down owned previews without affecting other sessions.
	teardownJob, teardownAddr := startPreviewForSession(t, svc, "sess-teardown", wsDir)
	keeperJob, keeperAddr := startPreviewForSession(t, svc, "sess-keeper", wsDir)
	testutil.FailErr(t, "dispose teardown session", hostRT.Commands.DisposeProgramSession(t.Context(), "sess-teardown"))
	if after := ctrl.ListBackgroundProcesses(t.Context(), "sess-teardown"); len(after) != 0 {
		t.Fatalf("teardown preview %q remained listed: %+v", teardownJob, after)
	}
	if staleResp, getErr := http.Get("http://" + teardownAddr + "/index.html"); getErr == nil {
		_ = staleResp.Body.Close()
		t.Fatalf("expected disposed session listener on %s closed", teardownAddr)
	}
	keeperResp, err := http.Get("http://" + keeperAddr + "/index.html")
	testutil.FailErr(t, "GET unaffected keeper preview", err)
	_ = keeperResp.Body.Close()
	if keeperResp.StatusCode != http.StatusOK {
		t.Fatalf("keeper preview status = %d, want 200", keeperResp.StatusCode)
	}
	testutil.FailErr(t, "cleanup keeper preview", hostRT.Commands.StopPythonPreviewJobForSession(t.Context(), "sess-keeper", keeperJob))
}

type failingPreviewStopController struct {
	stopErr error
}

func (f failingPreviewStopController) ActivePythonPreviewJobsForSession(string) []pythonadmission.PreviewListenerRecord {
	return nil
}

func (f failingPreviewStopController) StopPythonPreviewJobForSession(context.Context, string, string) error {
	return f.stopErr
}

func TestPythonPreviewStopPreservesOperationalErrorsAndCommandStopSchema(t *testing.T) {
	t.Parallel()

	// Operational/cancellation error is preserved instead of falling through.
	opErr := errors.New("shutdown timed out")
	ctrl := processcontrol.New(nil, nil, nil, nil, nil)
	ctrl.SetPythonPreviews(failingPreviewStopController{stopErr: opErr})
	if _, err := ctrl.StopBackgroundProcess("sess-1", "preview-1"); !errors.Is(err, opErr) {
		t.Fatalf("StopBackgroundProcess err = %v, want %v", err, opErr)
	}

	// Real command_stop schema accepts returned preview handle and stops owned preview;
	// cancelled context preserves context.Canceled without removing the live listener.
	wsDir := t.TempDir()
	testutil.FailErr(t, "write index.html", os.WriteFile(filepath.Join(wsDir, "index.html"), []byte("ok"), 0o644))
	svc, err := portablepython.NewService(t.Context(), portablepython.ServiceConfig{AllowMissingRuntime: true})
	testutil.FailErr(t, "new portablepython service", err)
	t.Cleanup(func() { _ = svc.Close(context.Background()) })

	hostRT, err := toolhost.NewRuntime(toolhost.RuntimeConfig{
		ConfigRoot: configlayout.FindModuleRoot(),
		Catalog:    extpackstest.StockCatalog(t),
	})
	testutil.FailErr(t, "new toolhost runtime", err)
	hostRT.Commands.SetPortablePython(svc)

	jobID, addr := startPreviewForSession(t, svc, "sess-cmdstop", wsDir)
	args := map[string]any{"handle": jobID}
	schemaCfg, err := toolschema.LoadPackCatalog(extpackstest.StockCatalog(t))
	testutil.FailErr(t, "load tool schema catalog", err)
	meta, ok := schemaCfg.ToolMeta("command_stop")
	if !ok {
		t.Fatal("command_stop schema missing")
	}
	tc := tools.ToolContext{Identity: tools.ToolIdentity{SessionID: "sess-cmdstop"}}
	if reject := tools.ValidateCallArguments("command_stop", args, meta.ArgsSchema, tc); reject != nil {
		t.Fatalf("command_stop schema rejected preview handle %q: %v", jobID, reject)
	}

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := hostRT.Registry.Execute(canceledCtx, "command_stop", args, tc); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled command_stop err = %v, want context.Canceled", err)
	}

	raw, err := hostRT.Registry.Execute(t.Context(), "command_stop", args, tc)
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
	if staleResp, getErr := http.Get("http://" + addr + "/index.html"); getErr == nil {
		_ = staleResp.Body.Close()
		t.Fatalf("expected preview listener on %s closed after command_stop", addr)
	}
}
