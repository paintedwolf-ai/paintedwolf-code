package portablepython

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/session/processcontrol"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/toolhost"
)

type blockingPreviewRegistry struct {
	inner     *pythonadmission.MemorySessionJobRegistry
	entered   chan string
	release   chan struct{}
	enterOnce sync.Once
}

func (r *blockingPreviewRegistry) RegisterPreviewJob(ctx context.Context, rec pythonadmission.PreviewListenerRecord) error {
	if err := r.inner.RegisterPreviewJob(ctx, rec); err != nil {
		return err
	}
	r.enterOnce.Do(func() {
		r.entered <- rec.Address
	})
	<-r.release
	return nil
}

func (r *blockingPreviewRegistry) UnregisterPreviewJob(ctx context.Context, jobID string, rec pythonadmission.PreviewListenerRecord) error {
	return r.inner.UnregisterPreviewJob(ctx, jobID, rec)
}

func newPreviewOnlyTestService(t *testing.T) *Service {
	t.Helper()
	svc := &Service{
		clock:            pythonruntime.NewSystemClock(),
		jobRegistry:      pythonadmission.NewMemorySessionJobRegistry(),
		activePreviews:   make(map[string]*pythonadmission.PreviewListener),
		disposedSessions: make(map[string]struct{}),
	}
	t.Cleanup(func() { _ = svc.Close(context.Background()) })
	return svc
}

func startServicePreview(t *testing.T, svc *Service, sessionID, dir string, reg pythonadmission.SessionJobRegistry) (*ToolResponse, error) {
	t.Helper()
	store := pythondocuments.NewHostDocumentStore([]pythondocuments.HostRootConfig{{ID: "ws", Dir: dir}}, nil, nil)
	overlay := pythondocuments.NewOverlayAdapter(pythondocuments.OverlayConfig{
		ExecutionID: "exec-" + sessionID,
		Store:       store,
		Roots:       []pythondocuments.RootSpec{{ID: "ws", Label: "ws", Default: true}},
	})
	memAdm := pythonadmission.NewMemoryEvidenceStore()
	memDoc := pythondocuments.NewEvidenceLog()
	obs := pythonadmission.NewAdmissionObserver(pythonadmission.ObserverConfig{
		ExecutionID: "exec-" + sessionID,
		CallID:      "call-" + sessionID,
		Evidence:    memAdm,
	})
	req := ToolRequest{
		SessionID: sessionID,
		CallID:    "call-" + sessionID,
		Args:      []string{"--bind", "127.0.0.1", "0"},
		Admission: AdmissionOptions{JobRegistry: reg},
	}
	return svc.executePreview(t.Context(), req, "exec-"+sessionID, overlay, obs, pythonruntime.NewStopLatch(), memAdm, memAdm, memDoc)
}

func TestProductionServicePreviewSessionOwnershipAndDisposalOverlap(t *testing.T) {
	t.Parallel()
	wsDir := t.TempDir()
	testutil.FailErr(t, "write index.html", os.WriteFile(filepath.Join(wsDir, "index.html"), []byte("<h1>prod-preview</h1>"), 0o644))
	client := &http.Client{Timeout: 2 * time.Second}

	svc := newPreviewOnlyTestService(t)
	hostRT, err := toolhost.NewRuntime(toolhost.RuntimeConfig{
		ConfigRoot: configlayout.FindModuleRoot(),
		Catalog:    extpackstest.StockCatalog(t),
	})
	testutil.FailErr(t, "new toolhost runtime", err)
	hostRT.Commands.SetPortablePython(svc)

	ctrl := processcontrol.New(nil, nil, nil, nil, nil)
	ctrl.SetPythonPreviews(hostRT.Commands)

	// Start two previews on distinct sessions through real Service + CommandServices.
	ownerResp, err := startServicePreview(t, svc, "sess-owner", wsDir, nil)
	testutil.FailErr(t, "start owner preview", err)
	keeperResp, err := startServicePreview(t, svc, "sess-keeper", wsDir, nil)
	testutil.FailErr(t, "start keeper preview", err)

	ownerJob, ownerAddr := ownerResp.PreviewRecord.JobID, ownerResp.PreviewRecord.Address
	keeperJob, keeperAddr := keeperResp.PreviewRecord.JobID, keeperResp.PreviewRecord.Address

	// Cross-session isolation and sentinel not-found on wrong session.
	if err := hostRT.Commands.StopPythonPreviewJobForSession(t.Context(), "sess-keeper", ownerJob); !errors.Is(err, pythonadmission.ErrPreviewJobNotFound) {
		t.Fatalf("wrong-session stop err = %v, want ErrPreviewJobNotFound", err)
	}
	if list := ctrl.ListBackgroundProcesses(t.Context(), "sess-owner"); len(list) != 1 || list[0].ProcessID != ownerJob {
		t.Fatalf("owner list = %+v, want [%q]", list, ownerJob)
	}

	// CommandServices.DisposeProgramSession closes owner preview while keeper survives.
	testutil.FailErr(t, "dispose owner session", hostRT.Commands.DisposeProgramSession(t.Context(), "sess-owner"))
	if after := hostRT.Commands.ActivePythonPreviewJobsForSession("sess-owner"); len(after) != 0 {
		t.Fatalf("owner preview survived disposal: %+v", after)
	}
	if staleResp, getErr := client.Get("http://" + ownerAddr + "/index.html"); getErr == nil {
		_ = staleResp.Body.Close()
		t.Fatalf("owner listener %s still reachable after disposal", ownerAddr)
	}
	keeperHTTP, err := client.Get("http://" + keeperAddr + "/index.html")
	testutil.FailErr(t, "GET keeper preview after owner disposal", err)
	body, err := io.ReadAll(keeperHTTP.Body)
	_ = keeperHTTP.Body.Close()
	testutil.FailErr(t, "read keeper body", err)
	if keeperHTTP.StatusCode != http.StatusOK || string(body) != "<h1>prod-preview</h1>" {
		t.Fatalf("keeper GET = (%d, %q)", keeperHTTP.StatusCode, string(body))
	}
	testutil.FailErr(t, "stop keeper preview", hostRT.Commands.StopPythonPreviewJobForSession(t.Context(), "sess-keeper", keeperJob))

	// Deterministic overlap: in-flight preview start paused inside RegisterPreviewJob
	// while DisposeProgramSession runs must never survive teardown.
	blocker := &blockingPreviewRegistry{
		inner:   pythonadmission.NewMemorySessionJobRegistry(),
		entered: make(chan string, 1),
		release: make(chan struct{}),
	}
	done := make(chan error, 1)
	go func() {
		_, startErr := startServicePreview(t, svc, "sess-race", wsDir, blocker)
		done <- startErr
	}()

	raceAddr := <-blocker.entered
	testutil.FailErr(t, "dispose sess-race during in-flight preview start", hostRT.Commands.DisposeProgramSession(t.Context(), "sess-race"))
	close(blocker.release)

	if startErr := <-done; startErr == nil {
		t.Fatal("expected overlapping preview start to fail after session disposal")
	}
	if active := hostRT.Commands.ActivePythonPreviewJobsForSession("sess-race"); len(active) != 0 {
		t.Fatalf("overlapping preview survived teardown: %+v", active)
	}
	if staleResp, getErr := client.Get("http://" + raceAddr + "/index.html"); getErr == nil {
		_ = staleResp.Body.Close()
		t.Fatalf("overlapping listener %s remained reachable after teardown", raceAddr)
	}
}
