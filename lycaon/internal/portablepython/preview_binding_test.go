package portablepython_test

import (
	"context"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
)

type previewBindingFixture struct {
	mainDir         string
	docsDir         string
	siteDir         string
	syntheticSecret string
	revoked         atomic.Bool
	store           *pythondocuments.HostDocumentStore
	specs           []pythondocuments.RootSpec
}

func newPreviewBindingFixture(t *testing.T) *previewBindingFixture {
	t.Helper()
	base := t.TempDir()
	f := &previewBindingFixture{
		mainDir:         filepath.Join(base, "main"),
		syntheticSecret: "synthetic-" + strings.Repeat("k", 16),
	}
	f.docsDir = filepath.Join(base, "docs-"+f.syntheticSecret)
	f.siteDir = filepath.Join(f.docsDir, "site")
	subEscapeDir := filepath.Join(f.siteDir, "sub_escape")
	testutil.FailErr(t, "mkdir main", os.MkdirAll(f.mainDir, 0o755))
	testutil.FailErr(t, "mkdir sub_escape", os.MkdirAll(subEscapeDir, 0o755))
	testutil.FailErr(t, "write outside", os.WriteFile(filepath.Join(f.docsDir, "outside.txt"), []byte("OUTSIDE_READABLE\n"), 0o644))
	testutil.FailErr(t, "write index", os.WriteFile(filepath.Join(f.siteDir, "index.html"), []byte("<h1>SITE_INDEX</h1>"), 0o644))
	testutil.FailErr(t, "write a..b", os.WriteFile(filepath.Join(f.siteDir, "a..b"), []byte("DOTDOT_FILENAME_OK"), 0o644))
	testutil.FailErr(t, "symlink escape", os.Symlink("../outside.txt", filepath.Join(f.siteDir, "escape.txt")))
	testutil.FailErr(t, "symlink index escape", os.Symlink("../../outside.txt", filepath.Join(subEscapeDir, "index.html")))

	f.store = pythondocuments.NewHostDocumentStore([]pythondocuments.HostRootConfig{
		{ID: "root-main", Branch: "main-branch", Dir: f.mainDir},
		{
			ID:     "root-docs",
			Branch: "docs-branch",
			Dir:    f.docsDir,
			AdmitPath: func(_ context.Context, _ string, _ pythondocuments.PathUse, _ bool) error {
				if f.revoked.Load() {
					return fs.ErrPermission
				}
				return nil
			},
		},
	}, nil, nil)
	f.specs = []pythondocuments.RootSpec{
		{ID: "root-main", Label: "main", Branch: "main-branch", GuestPath: filepath.ToSlash(f.mainDir), Default: true},
		{ID: "root-docs", Label: "docs", Branch: "docs-branch", GuestPath: filepath.ToSlash(f.docsDir)},
	}
	return f
}

func TestPreviewListenerBindsCanonicalSubdirectoryRejectsEscapesReplacementAndRevocation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cases := []struct {
		name     string
		absolute bool
	}{
		{name: "cwd-relative sibling subdirectory", absolute: false},
		{name: "absolute sibling subdirectory", absolute: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newPreviewBindingFixture(t)
			cwd, dir := filepath.ToSlash(f.docsDir), "site"
			if tc.absolute {
				cwd, dir = filepath.ToSlash(f.mainDir), filepath.ToSlash(f.siteDir)
			}
			verifyPreviewBoundSubdirectory(t, ctx, f.store, f.specs, &f.revoked, f.siteDir, f.syntheticSecret, cwd, dir)
		})
	}

	t.Run("directory index admission denial settles directory read", func(t *testing.T) {
		t.Parallel()
		f := newPreviewBindingFixture(t)
		verifyPreviewDirectoryIndexDenialSettled(t, ctx, f.store, f.specs, &f.revoked, f.docsDir)
	})

	// Directory replacement denies subsequent reads on a live listener.
	t.Run("directory replacement", func(t *testing.T) {
		t.Parallel()
		f := newPreviewBindingFixture(t)
		verifyPreviewDirectoryReplacement(t, ctx, f.store, f.specs, &f.revoked, f.docsDir, f.siteDir)
	})
}

func verifyPreviewBoundSubdirectory(
	t *testing.T,
	ctx context.Context,
	store *pythondocuments.HostDocumentStore,
	specs []pythondocuments.RootSpec,
	revoked *atomic.Bool,
	siteDir, syntheticSecret, cwd, dir string,
) {
	t.Helper()
	revoked.Store(false)
	overlay := pythondocuments.NewOverlayAdapter(pythondocuments.OverlayConfig{
		ExecutionID: "exec-preview-bind",
		Store:       store,
		Roots:       specs,
		CWD:         cwd,
	})
	evidence := pythonadmission.NewMemoryEvidenceStore()
	var (
		mu       sync.Mutex
		recorded []pythonruntime.ReachedOperation
	)
	obs := pythonadmission.NewAdmissionObserver(pythonadmission.ObserverConfig{
		ExecutionID: "exec-preview-bind",
		Evidence:    evidence,
		Policy: func(_ context.Context, op pythonruntime.ReachedOperation) pythonadmission.PolicyDecision {
			mu.Lock()
			recorded = append(recorded, op)
			mu.Unlock()
			return pythonadmission.PolicyDecision{Kind: pythonruntime.DecisionAllow}
		},
	})
	jobs := pythonadmission.NewMemorySessionJobRegistry()
	screenDisplay := func(raw string) string {
		return strings.ReplaceAll(raw, syntheticSecret, "[REDACTED]")
	}
	pl, err := pythonadmission.StartPreviewListener(ctx, pythonadmission.PreviewConfig{
		ExecutionID:   "exec-preview-bind",
		CallID:        "call-preview-bind",
		CWD:           cwd,
		Args:          []string{"--directory", dir, "0"},
		Workspace:     overlay,
		Observer:      obs,
		JobRegistry:   jobs,
		ScreenDisplay: screenDisplay,
	})
	testutil.FailErr(t, "StartPreviewListener", err)
	defer func() { _ = pl.Stop(ctx) }()

	// Display spelling is screened and separate from canonical targets.
	rec := pl.Record()
	wantScreenedDir := screenDisplay(filepath.ToSlash(siteDir))
	if rec.Directory == "" || rec.Directory != wantScreenedDir || strings.Contains(rec.Directory, syntheticSecret) {
		t.Fatalf("preview display directory = %q, want %q", rec.Directory, wantScreenedDir)
	}

	// Valid index.html request.
	respIdx, err := http.Get("http://" + pl.Address() + "/")
	testutil.FailErr(t, "GET /", err)
	bodyIdx, _ := io.ReadAll(respIdx.Body)
	_ = respIdx.Body.Close()
	if respIdx.StatusCode != http.StatusOK || string(bodyIdx) != "<h1>SITE_INDEX</h1>" {
		t.Fatalf("GET / = %d %q, want 200 SITE_INDEX", respIdx.StatusCode, string(bodyIdx))
	}

	// Legitimate filename containing ".." (a..b) is served.
	respDotDot, err := http.Get("http://" + pl.Address() + "/a..b")
	testutil.FailErr(t, "GET /a..b", err)
	bodyDotDot, _ := io.ReadAll(respDotDot.Body)
	_ = respDotDot.Body.Close()
	if respDotDot.StatusCode != http.StatusOK || string(bodyDotDot) != "DOTDOT_FILENAME_OK" {
		t.Fatalf("GET /a..b = %d %q, want 200 DOTDOT_FILENAME_OK", respDotDot.StatusCode, string(bodyDotDot))
	}

	// Traversal component is rejected.
	reqTrav, err := http.NewRequest(http.MethodGet, "http://"+pl.Address()+"/x", nil)
	testutil.FailErr(t, "new traversal request", err)
	reqTrav.URL.Path = "/../outside.txt"
	respTrav, err := http.DefaultClient.Do(reqTrav)
	testutil.FailErr(t, "GET traversal", err)
	_ = respTrav.Body.Close()
	if respTrav.StatusCode != http.StatusForbidden {
		t.Fatalf("GET /../outside.txt status = %d, want 403", respTrav.StatusCode)
	}

	// Symlink to an otherwise readable file outside site/ is rejected.
	respEsc, err := http.Get("http://" + pl.Address() + "/escape.txt")
	testutil.FailErr(t, "GET /escape.txt", err)
	_ = respEsc.Body.Close()
	if respEsc.StatusCode != http.StatusForbidden {
		t.Fatalf("GET /escape.txt status = %d, want 403", respEsc.StatusCode)
	}

	// Index symlink pointing outside site/ is rejected.
	respIdxEsc, err := http.Get("http://" + pl.Address() + "/sub_escape/")
	testutil.FailErr(t, "GET /sub_escape/", err)
	_ = respIdxEsc.Body.Close()
	if respIdxEsc.StatusCode != http.StatusForbidden {
		t.Fatalf("GET /sub_escape/ status = %d, want 403", respIdxEsc.StatusCode)
	}

	mu.Lock()
	ops := append([]pythonruntime.ReachedOperation(nil), recorded...)
	mu.Unlock()
	assertPreviewCanonicalOpsAndDenProjection(t, ops, evidence, rec)

	// Permission revocation denies subsequent reads.
	revoked.Store(true)
	respRev, err := http.Get("http://" + pl.Address() + "/a..b")
	testutil.FailErr(t, "GET after revocation", err)
	_ = respRev.Body.Close()
	if respRev.StatusCode != http.StatusForbidden {
		t.Fatalf("GET after revocation status = %d, want 403", respRev.StatusCode)
	}
	revoked.Store(false)
}

func assertPreviewCanonicalOpsAndDenProjection(
	t *testing.T,
	ops []pythonruntime.ReachedOperation,
	evidence *pythonadmission.MemoryEvidenceStore,
	rec pythonadmission.PreviewListenerRecord,
) {
	t.Helper()
	var sawBind, sawIndex, sawDotDot bool
	for _, op := range ops {
		if strings.HasPrefix(op.Target.RelPath, "/") {
			t.Fatalf("recorded operation %s has absolute RelPath %q", op.Operation, op.Target.RelPath)
		}
		if op.Target.RootID != "root-docs" || op.Target.Branch != "docs-branch" {
			t.Fatalf("recorded operation %s target = %+v, want root-docs/docs-branch", op.Operation, op.Target)
		}
		switch {
		case op.Operation == "preview.bind" && op.Target.RelPath == "site":
			sawBind = true
		case op.Operation == "preview.read" && op.Target.RelPath == "site/index.html":
			sawIndex = true
		case op.Operation == "preview.read" && op.Target.RelPath == "site/a..b":
			sawDotDot = true
		}
	}
	if !sawBind || !sawIndex || !sawDotDot {
		t.Fatalf("missing expected canonical targets: bind=%v index=%v a..b=%v ops=%+v", sawBind, sawIndex, sawDotDot, ops)
	}
	for _, adm := range evidence.Admissions() {
		if adm.Operation == "preview.read" && adm.Decision == pythonruntime.DecisionAllow && adm.Outcome == nil {
			t.Fatalf("admitted preview.read %s (%s) missing terminal outcome: %+v", adm.OperationID, adm.Target.RelPath, adm)
		}
	}

	ledger := pythonevidence.NewExecutionLedger(pythonevidence.ExecutionRecord{
		ExecutionID: "exec-preview-bind",
		SessionID:   "sess-preview",
		Actor:       "agent:coder",
		View:        "workspace",
	}, pythonevidence.TestSecretScreener{}, nil)
	testutil.FailErr(t, "RecordPreviewListener", ledger.RecordPreviewListener(rec, "op-preview-bind"))
	proj := pythonevidence.ProjectForDen(ledger, pythonevidence.ViewerScope{
		Role:      pythonevidence.RoleCoordinator,
		SessionID: "sess-preview",
		Actor:     "agent:coder",
		View:      "workspace",
	})
	if len(proj.PreviewListeners) != 1 || proj.PreviewListeners[0].Directory != rec.Directory {
		t.Fatalf("Den preview projection = %+v, want directory %q", proj.PreviewListeners, rec.Directory)
	}
}

func verifyPreviewDirectoryIndexDenialSettled(
	t *testing.T,
	ctx context.Context,
	store *pythondocuments.HostDocumentStore,
	specs []pythondocuments.RootSpec,
	revoked *atomic.Bool,
	docsDir string,
) {
	t.Helper()
	revoked.Store(false)
	overlay := pythondocuments.NewOverlayAdapter(pythondocuments.OverlayConfig{
		ExecutionID: "exec-preview-idx-deny",
		Store:       store,
		Roots:       specs,
		CWD:         filepath.ToSlash(docsDir),
	})
	evidence := pythonadmission.NewMemoryEvidenceStore()
	obs := pythonadmission.NewAdmissionObserver(pythonadmission.ObserverConfig{
		ExecutionID: "exec-preview-idx-deny",
		Evidence:    evidence,
		Policy: func(_ context.Context, op pythonruntime.ReachedOperation) pythonadmission.PolicyDecision {
			if op.Operation == "preview.read" && op.Target.RelPath == "site/index.html" {
				return pythonadmission.PolicyDecision{Kind: pythonruntime.DecisionDeny, Condition: pythonadmission.ConditionEffectDenied}
			}
			return pythonadmission.PolicyDecision{Kind: pythonruntime.DecisionAllow}
		},
	})
	pl, err := pythonadmission.StartPreviewListener(ctx, pythonadmission.PreviewConfig{
		ExecutionID: "exec-preview-idx-deny",
		CWD:         filepath.ToSlash(docsDir),
		Args:        []string{"--directory", "site", "0"},
		Workspace:   overlay,
		Observer:    obs,
		JobRegistry: pythonadmission.NewMemorySessionJobRegistry(),
	})
	testutil.FailErr(t, "StartPreviewListener for index denial", err)
	defer func() { _ = pl.Stop(ctx) }()

	resp, err := http.Get("http://" + pl.Address() + "/")
	testutil.FailErr(t, "GET / with denied index", err)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("GET / with denied index status = %d, want 403", resp.StatusCode)
	}
	var sawDirSettled, sawIdxDenied bool
	for _, adm := range evidence.Admissions() {
		if adm.Operation != "preview.read" {
			continue
		}
		if adm.Target.RelPath == "site" {
			if adm.Outcome == nil || adm.Outcome.Succeeded || adm.Outcome.Errno != pythonruntime.ErrnoEACCES {
				t.Fatalf("directory read admission not settled as EACCES on index denial: %+v", adm)
			}
			sawDirSettled = true
		}
		if adm.Target.RelPath == "site/index.html" && adm.Decision != pythonruntime.DecisionAllow {
			sawIdxDenied = true
		}
	}
	if !sawDirSettled || !sawIdxDenied {
		t.Fatalf("expected settled dir read (%v) and denied index (%v), admissions=%+v", sawDirSettled, sawIdxDenied, evidence.Admissions())
	}
}

func verifyPreviewDirectoryReplacement(
	t *testing.T,
	ctx context.Context,
	store *pythondocuments.HostDocumentStore,
	specs []pythondocuments.RootSpec,
	revoked *atomic.Bool,
	docsDir, siteDir string,
) {
	t.Helper()
	revoked.Store(false)
	overlay := pythondocuments.NewOverlayAdapter(pythondocuments.OverlayConfig{
		ExecutionID: "exec-preview-replace",
		Store:       store,
		Roots:       specs,
		CWD:         filepath.ToSlash(docsDir),
	})
	obs := pythonadmission.NewAdmissionObserver(pythonadmission.ObserverConfig{
		ExecutionID: "exec-preview-replace",
		Policy: func(_ context.Context, _ pythonruntime.ReachedOperation) pythonadmission.PolicyDecision {
			return pythonadmission.PolicyDecision{Kind: pythonruntime.DecisionAllow}
		},
	})
	jobs := pythonadmission.NewMemorySessionJobRegistry()
	pl, err := pythonadmission.StartPreviewListener(ctx, pythonadmission.PreviewConfig{
		ExecutionID: "exec-preview-replace",
		CWD:         filepath.ToSlash(docsDir),
		Args:        []string{"--directory", "site", "0"},
		Workspace:   overlay,
		Observer:    obs,
		JobRegistry: jobs,
	})
	testutil.FailErr(t, "StartPreviewListener for replacement", err)
	defer func() { _ = pl.Stop(ctx) }()

	oldSite := filepath.Join(docsDir, "site-old")
	testutil.FailErr(t, "rename site", os.Rename(siteDir, oldSite))
	testutil.FailErr(t, "recreate site", os.MkdirAll(siteDir, 0o755))
	testutil.FailErr(t, "write swapped index", os.WriteFile(filepath.Join(siteDir, "index.html"), []byte("SWAPPED"), 0o644))

	respSwapped, err := http.Get("http://" + pl.Address() + "/")
	testutil.FailErr(t, "GET after directory replacement", err)
	_ = respSwapped.Body.Close()
	if respSwapped.StatusCode != http.StatusForbidden {
		t.Fatalf("GET after directory replacement status = %d, want 403", respSwapped.StatusCode)
	}
}
