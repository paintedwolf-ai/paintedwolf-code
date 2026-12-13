package processcontrol_test

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/session/processcontrol"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/toolhost/configlayout"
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
