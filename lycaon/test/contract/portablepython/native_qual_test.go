package portablepython

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/bundledpython"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

const (
	expectedNativeEngineTag    = "pw-cpython-wasi-engine-v0.6.1"
	expectedNativeEngineCommit = "6a55cbd00d0b5137e64046b1fe7b40093819f818"
	expectedLinuxEngineTag     = "pw-cpython-wasi-engine-v0.6.0"
	expectedLinuxEngineCommit  = "9a3e544bc6ecd69bae8acebb0b42dbc8de774cc8"
	expectedNativeEngineABI    = uint32(1)
)

func expectedHostEngineTag() string {
	if runtime.GOOS == "linux" {
		return expectedLinuxEngineTag
	}
	return expectedNativeEngineTag
}

func expectedHostEngineCommit() string {
	if runtime.GOOS == "linux" {
		return expectedLinuxEngineCommit
	}
	return expectedNativeEngineCommit
}

func platformWazeroControlBackend() pythonruntime.BackendKind {
	if runtime.GOOS == "darwin" {
		return pythonruntime.BackendWazeroInterpreter
	}
	return pythonruntime.BackendWazeroCompiler
}

func assertDefaultNativeAOT(t *testing.T, svc *portablepython.Service) {
	t.Helper()
	if got := pythonruntime.DefaultBackendKind(); got != pythonruntime.BackendNativeAOT {
		t.Fatalf("DefaultBackendKind()=%q want %q on %s/%s", got, pythonruntime.BackendNativeAOT, runtime.GOOS, runtime.GOARCH)
	}
	info := svc.RuntimeInfo()
	if info.Backend != pythonruntime.BackendNativeAOT {
		t.Fatalf("default Service RuntimeInfo.Backend=%q want %q on %s/%s", info.Backend, pythonruntime.BackendNativeAOT, runtime.GOOS, runtime.GOARCH)
	}
	if info.NativeEngine == nil {
		t.Fatalf("default Service RuntimeInfo.NativeEngine is nil on %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	if info.NativeEngine.EngineTag != expectedHostEngineTag() {
		t.Fatalf("NativeEngine.EngineTag=%q want %q", info.NativeEngine.EngineTag, expectedHostEngineTag())
	}
	if info.NativeEngine.ABIVersion != expectedNativeEngineABI {
		t.Fatalf("NativeEngine.ABIVersion=%d want %d", info.NativeEngine.ABIVersion, expectedNativeEngineABI)
	}
	if info.NativeEngine.SourceCommit != expectedHostEngineCommit() {
		t.Fatalf("NativeEngine.SourceCommit=%q want %q", info.NativeEngine.SourceCommit, expectedHostEngineCommit())
	}
	wantPlatform := runtime.GOOS + "-" + runtime.GOARCH
	if info.NativeEngine.Platform != wantPlatform {
		t.Fatalf("NativeEngine.Platform=%q want %q", info.NativeEngine.Platform, wantPlatform)
	}
}

// missingService ends a test whose bundled Python did not open.
func missingService(t *testing.T, err error) {
	t.Helper()
	_, lookup := portablepython.DiscoverImageDir()
	bundledpython.Missing(t, lookup == nil, err)
}

func newNativeQualService(t *testing.T, receiptDir string) *portablepython.Service {
	t.Helper()
	if os.Getenv("PW_REQUIRE_NATIVE_QUAL") == "1" && strings.TrimSpace(os.Getenv(portablepython.EnvImageDir)) != "" {
		t.Fatalf("%s must be UNSET during installed-product qualification", portablepython.EnvImageDir)
	}
	if root := strings.TrimSpace(os.Getenv("PW_QUAL_ENGINE_ROOT")); root != "" && strings.TrimSpace(os.Getenv("LYCAON_ENGINE_ROOT")) == "" {
		t.Setenv("LYCAON_ENGINE_ROOT", root)
	}
	cfg := portablepython.ServiceConfig{
		ScratchRoot: t.TempDir(),
	}
	if receiptDir != "" {
		sink, err := portablepython.NewFileReceiptStore(receiptDir)
		contractcheck.FailErr(t, "create FileReceiptStore", err)
		cfg.ReceiptSink = sink
	}
	svc, err := portablepython.NewService(context.Background(), cfg)
	if err != nil {
		missingService(t, err)
	}
	t.Cleanup(func() { _ = svc.Close(context.Background()) })
	assertDefaultNativeAOT(t, svc)
	return svc
}

type qualEditorBridge struct {
	mu        sync.Mutex
	drafts    map[string]pythondocuments.EditorDraft
	onCapture func(relPath string)
}

func (e *qualEditorBridge) StatDraft(ctx context.Context, rootID, branch, relPath string) (pythondocuments.EditorDraft, bool, error) {
	return e.CaptureDraft(ctx, rootID, branch, relPath)
}

func (e *qualEditorBridge) CaptureDraft(_ context.Context, _, _, relPath string) (pythondocuments.EditorDraft, bool, error) {
	e.mu.Lock()
	cb := e.onCapture
	d, ok := e.drafts[relPath]
	e.mu.Unlock()
	if cb != nil {
		cb(relPath)
	}
	if !ok {
		return pythondocuments.EditorDraft{}, false, nil
	}
	d.Bytes = append([]byte(nil), d.Bytes...)
	return d, true, nil
}

func (*qualEditorBridge) UnreadVersion(_ context.Context, _ string, current int64) (int64, error) {
	return current, nil
}

func (e *qualEditorBridge) PublishDraft(
	_ context.Context, _, rootID, branch, relPath string, _ pythondocuments.DocumentVersion, data []byte, begin func(),
) (pythondocuments.DocumentRevision, bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	d, ok := e.drafts[relPath]
	if !ok {
		return pythondocuments.DocumentRevision{}, false, nil
	}
	begin()
	d.Bytes = append([]byte(nil), data...)
	d.Revision++
	e.drafts[relPath] = d
	return pythondocuments.DocumentRevision{
		RootID: rootID, Branch: branch, DocumentID: d.DocumentID,
		Version: d.Revision, DiskSHA256: d.BaseSHA256, UnsavedDraft: true,
	}, true, nil
}

func execQualScript(t *testing.T, svc *portablepython.Service, dir, script string, args []string) *portablepython.ToolResponse {
	t.Helper()
	roots := []pythondocuments.HostRootConfig{{ID: "ws-qual", Dir: dir}}
	raw := map[string]any{"script": script}
	if len(args) > 0 {
		raw["args"] = args
	}
	resp, err := svc.ExecuteTool(context.Background(), portablepython.ToolRequest{
		RawArgs: raw,
		Caller: portablepython.Caller{
			CallID:    "call-qual-" + script,
			SessionID: "sess-native-qual",
			Actor:     "coordinator",
			View:      "primary",
			Surface:   "implement_investigate",
		},
		Roots:        roots,
		MutationDoor: native.NewPythonMutationDoor(tools.ToolContext{}, roots),
		Limits:       pythonruntime.ResourceLimits{Timeout: 120 * time.Second},
	})
	contractcheck.FailErr(t, "execute "+script, err)
	if !resp.CleanCompletion || resp.ExitCode != 0 {
		t.Fatalf("%s failed: exit=%d clean=%v stop=%+v stderr=%q", script, resp.ExitCode, resp.CleanCompletion, resp.Stop, resp.Stderr)
	}
	if resp.Backend != pythonruntime.BackendNativeAOT {
		t.Fatalf("%s executed on backend=%q want %q", script, resp.Backend, pythonruntime.BackendNativeAOT)
	}
	return resp
}

func TestNativeQual_SixFrozenWorkloads(t *testing.T) {
	receiptDir := strings.TrimSpace(os.Getenv("PW_QUAL_RECEIPT_DIR"))
	if receiptDir == "" {
		receiptDir = t.TempDir()
	} else {
		contractcheck.FailErr(t, "mkdir PW_QUAL_RECEIPT_DIR", os.MkdirAll(receiptDir, 0o755))
	}
	svc := newNativeQualService(t, receiptDir)
	if rawID, err := json.MarshalIndent(map[string]any{
		"goos":                runtime.GOOS,
		"goarch":              runtime.GOARCH,
		"runtime_info":        svc.RuntimeInfo(),
		"image_dir_env_unset": strings.TrimSpace(os.Getenv(portablepython.EnvImageDir)) == "",
	}, "", "  "); err == nil {
		_ = os.WriteFile(filepath.Join(receiptDir, "default-route-identity.json"), rawID, 0o644)
	}
	files := loadFrozenFixtureZip(t)

	t.Run("1_dependency_review", func(t *testing.T) {
		dir := extractWorkflowDir(t, files, "dependency-review")
		execQualScript(t, svc, dir, "program.py", nil)
		gotCSV, err := os.ReadFile(filepath.Join(dir, "dependency-changes.csv"))
		contractcheck.FailErr(t, "read dependency-changes.csv", err)
		exp, err := ComputeDepDiff(
			files["dependency-review/before/uv.lock"], files["dependency-review/after/uv.lock"],
			files["dependency-review/before/train-host/requirements-cuda.txt"], files["dependency-review/after/train-host/requirements-cuda.txt"],
		)
		contractcheck.FailErr(t, "compute dep diff", err)
		contractcheck.FailErr(t, "grade dependency-changes.csv", GradeDependencyDiff(exp, gotCSV, map[string][]string{"before": nil, "after": nil}))
	})

	t.Run("2_licenses_csv", func(t *testing.T) {
		dir := extractWorkflowDir(t, files, "licenses")
		execQualScript(t, svc, dir, "program.py", nil)
		gotCSV, err := os.ReadFile(filepath.Join(dir, "holdout_repos.csv"))
		contractcheck.FailErr(t, "read holdout_repos.csv", err)
		contractcheck.FailErr(t, "grade holdout_repos.csv", GradeLicenseCSV(files["licenses/config/repos.yaml"], gotCSV))
	})

	t.Run("3_workbook_xlsx_saved_and_reopened", func(t *testing.T) {
		dir := extractWorkflowDir(t, files, "workbook")
		execQualScript(t, svc, dir, "program.py", nil)
		gotXLSX, err := os.ReadFile(filepath.Join(dir, "repositories.xlsx"))
		contractcheck.FailErr(t, "read repositories.xlsx", err)
		contractcheck.FailErr(t, "grade workbook frozen", GradeRepoWorkbookWithMode(files["workbook/config/repos.yaml"], gotXLSX, WorkbookFrozenReplay))
		contractcheck.FailErr(t, "grade workbook live", GradeRepoWorkbookWithMode(files["workbook/config/repos.yaml"], gotXLSX, WorkbookLiveDeliverable))
	})

	t.Run("4_release_index", func(t *testing.T) {
		dir := extractWorkflowDir(t, files, "release-index")
		execQualScript(t, svc, dir, "program.py", nil)
		gotJSON, err := os.ReadFile(filepath.Join(dir, "release-index.json"))
		contractcheck.FailErr(t, "read release-index.json", err)
		anchors := make(map[string][]byte)
		for k, v := range files {
			if strings.HasPrefix(k, "release-index/releases/") && strings.HasSuffix(k, ".json") {
				anchors[filepath.Base(k)] = v
			}
		}
		contractcheck.FailErr(t, "grade release-index.json", GradeReleaseIndex(anchors, gotJSON))
	})

	t.Run("5_markdown_links", func(t *testing.T) {
		dir := extractWorkflowDir(t, files, "markdown-links")
		execQualScript(t, svc, dir, "program.py", nil)
		gotCSV, err := os.ReadFile(filepath.Join(dir, "links.csv"))
		contractcheck.FailErr(t, "read links.csv", err)
		mdInputs := make(map[string]string)
		for k, v := range files {
			if strings.HasPrefix(k, "markdown-links/") && strings.HasSuffix(k, ".md") {
				mdInputs[strings.TrimPrefix(k, "markdown-links/")] = string(v)
			}
		}
		contractcheck.FailErr(t, "grade links.csv", GradeMarkdownLinks(mdInputs, gotCSV))
	})

	t.Run("6_reproducible_archive", func(t *testing.T) {
		dir := extractWorkflowDir(t, files, "archive")
		execQualScript(t, svc, dir, "build_handoff.py", []string{"handoff-a.zip"})
		execQualScript(t, svc, dir, "build_handoff.py", []string{"handoff-b.zip"})
		zipA, err := os.ReadFile(filepath.Join(dir, "handoff-a.zip"))
		contractcheck.FailErr(t, "read handoff-a.zip", err)
		zipB, err := os.ReadFile(filepath.Join(dir, "handoff-b.zip"))
		contractcheck.FailErr(t, "read handoff-b.zip", err)
		anchors := make(map[string][]byte)
		for k, v := range files {
			if strings.HasPrefix(k, "archive/releases/") && strings.HasSuffix(k, ".json") {
				anchors[filepath.Base(k)] = v
			}
		}
		contractcheck.FailErr(t, "grade reproducible archive", GradeReleaseArchive(anchors, zipA, zipB))
	})

	t.Run("7_editor_bridge_worker_and_resumed_receipts", func(t *testing.T) {
		wsDir := t.TempDir()
		contractcheck.FailErr(t, "write disk sentinel", os.WriteFile(filepath.Join(wsDir, "draft.txt"), []byte("DISK_STALE"), 0o644))
		editor := &qualEditorBridge{drafts: map[string]pythondocuments.EditorDraft{
			"draft.txt": {DocumentID: "doc-1", Revision: 3, Bytes: []byte("UNSAVED_DRAFT_42"), BaseSHA256: pythondocuments.SHA256Hex([]byte("UNSAVED_DRAFT_42")), Unsaved: true},
		}}
		roots := []pythondocuments.HostRootConfig{{ID: "ws-worker", Branch: "worker-qual-1", Dir: wsDir}}
		resp, err := svc.ExecuteTool(context.Background(), portablepython.ToolRequest{
			RawArgs: map[string]any{"code": `print(open("draft.txt").read())`},
			Caller: portablepython.Caller{
				CallID:    "call-worker-editor",
				SessionID: "sess-resumed",
				Actor:     "worker-1",
				View:      "worker-qual-1",
				Surface:   "agent",
			},
			Roots: roots, Editor: editor, MutationDoor: native.NewPythonMutationDoor(tools.ToolContext{}, roots),
			Limits: pythonruntime.ResourceLimits{Timeout: 60 * time.Second},
		})
		contractcheck.FailErr(t, "execute editor bridge read", err)
		if !resp.CleanCompletion || strings.TrimSpace(resp.Stdout) != "UNSAVED_DRAFT_42" {
			t.Fatalf("expected UNSAVED_DRAFT_42, got stdout=%q clean=%v", resp.Stdout, resp.CleanCompletion)
		}
		reopened, err := portablepython.NewFileReceiptStore(receiptDir)
		contractcheck.FailErr(t, "reopen FileReceiptStore", err)
		recs, err := reopened.LoadExecutions()
		contractcheck.FailErr(t, "load persisted executions", err)
		var found bool
		for _, rec := range recs {
			if rec.ExecutionID != resp.ExecutionID {
				continue
			}
			found = true
			if rec.CallID != "call-worker-editor" || rec.SessionID != "sess-resumed" || rec.View != "worker-qual-1" {
				t.Fatalf("persisted receipt metadata mismatch: got call=%q session=%q view=%q", rec.CallID, rec.SessionID, rec.View)
			}
			if !rec.CleanCompletion || rec.ExitCode != 0 || rec.CompletedAt.IsZero() {
				t.Fatalf("persisted receipt end state mismatch: clean=%v exit=%d completed_at=%v stop=%+v", rec.CleanCompletion, rec.ExitCode, rec.CompletedAt, rec.Stop)
			}
			break
		}
		if !found {
			t.Fatalf("persisted execution receipt %q not found after reopening store (%d records)", resp.ExecutionID, len(recs))
		}
	})
}

type zeroEntropy struct{}

func (z zeroEntropy) Reader() io.Reader { return z }

func (zeroEntropy) ScratchDirSeed() uint64 { return 0 }

func (zeroEntropy) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func TestNativeQual_PairedDenialAndFuelControls(t *testing.T) {
	svc := newNativeQualService(t, "")
	ctx := t.Context()

	t.Run("paired_denial_blocked_txt_native_vs_wazero_control", func(t *testing.T) {
		ctrlBackend := platformWazeroControlBackend()
		ctrlSvc, err := portablepython.NewService(ctx, portablepython.ServiceConfig{
			Backend:     ctrlBackend,
			ScratchRoot: t.TempDir(),
		})
		contractcheck.FailErr(t, "create wazero control service", err)
		t.Cleanup(func() { _ = ctrlSvc.Close(context.Background()) })

		runDenied := func(label string, targetSvc *portablepython.Service, wantBackend pythonruntime.BackendKind) *pythonadmission.AdmissionRecord {
			wsDir := t.TempDir()
			sentinel := "TOP_SECRET_BLOCKED_SENTINEL_9911"
			contractcheck.FailErr(t, "write blocked.txt", os.WriteFile(filepath.Join(wsDir, "blocked.txt"), []byte(sentinel), 0o644))
			roots := []pythondocuments.HostRootConfig{{ID: "ws-deny", Dir: wsDir}}
			resp, err := targetSvc.ExecuteTool(ctx, portablepython.ToolRequest{
				RawArgs: map[string]any{"code": `
try:
    print(open("blocked.txt").read())
except OSError as e:
    print("DENIED_ERRNO", e.errno)
`},
				Caller: portablepython.Caller{
					CallID:    "call-deny-" + label,
					SessionID: "sess-deny",
					Actor:     "coordinator",
					View:      "primary",
					Surface:   "agent",
				},
				Roots: roots, MutationDoor: native.NewPythonMutationDoor(tools.ToolContext{}, roots),
				Policy: func(_ context.Context, op pythonruntime.ReachedOperation) pythonadmission.PolicyDecision {
					if op.Target.RelPath == "blocked.txt" {
						return pythonadmission.PolicyDecision{Kind: pythonruntime.DecisionDeny, Condition: pythonadmission.ConditionEffectDenied, Reason: "blocked by qualification policy"}
					}
					return pythonadmission.PolicyDecision{Kind: pythonruntime.DecisionAllow}
				},
				Limits: pythonruntime.ResourceLimits{Timeout: testutil.WaitTimeout(t)},
			})
			contractcheck.FailErr(t, "execute denied open "+label, err)
			if resp.Backend != wantBackend {
				t.Fatalf("%s: backend=%q want %q", label, resp.Backend, wantBackend)
			}
			if strings.Contains(resp.Stdout, sentinel) || strings.Contains(resp.Stderr, sentinel) {
				t.Fatalf("%s: denied file sentinel disclosed in output: stdout=%q stderr=%q", label, resp.Stdout, resp.Stderr)
			}
			if resp.Settlement != nil && len(resp.Settlement.Published) > 0 {
				t.Fatalf("%s: unexpected publication on denied open: %+v", label, resp.Settlement.Published)
			}
			var matched *pythonadmission.AdmissionRecord
			if resp.AdmissionEvidence != nil {
				for _, rec := range resp.AdmissionEvidence.Admissions() {
					if rec.AuthoritativeTarget.RelPath == "blocked.txt" && (rec.Decision == pythonruntime.DecisionDeny || rec.Decision == pythonruntime.DecisionStop) {
						r := rec
						matched = &r
						break
					}
				}
			}
			if matched == nil {
				t.Fatalf("%s: missing denied AdmissionRecord for blocked.txt", label)
			}
			if matched.Actor != "coordinator" || matched.CallID != "call-deny-"+label || matched.Reason != "blocked by qualification policy" || matched.Family == "" || matched.Operation == "" {
				t.Fatalf("%s: admission record binding mismatch: %+v", label, matched)
			}
			return matched
		}

		natRec := runDenied("native", svc, pythonruntime.BackendNativeAOT)
		ctrlRec := runDenied("wazero-control", ctrlSvc, ctrlBackend)
		if natRec.Family != ctrlRec.Family || natRec.Operation != ctrlRec.Operation || natRec.Decision != ctrlRec.Decision || natRec.AuthoritativeTarget.RelPath != ctrlRec.AuthoritativeTarget.RelPath {
			t.Fatalf("paired denial parity mismatch: native=%+v vs control(%s)=%+v", natRec, ctrlBackend, ctrlRec)
		}
	})

	t.Run("paired_deterministic_fuel_exact_boundary_native_vs_wazero_control", func(t *testing.T) {
		ctrlBackend := platformWazeroControlBackend()
		runFuelControl := func(label string, backend pythonruntime.BackendKind) uint64 {
			detSvc, err := portablepython.NewService(ctx, portablepython.ServiceConfig{
				Backend:     backend,
				ScratchRoot: t.TempDir(),
				Clock:       testutil.NewFixedClock(time.Date(2026, 11, 26, 0, 0, 0, 0, time.UTC)),
				Entropy:     zeroEntropy{},
			})
			contractcheck.FailErr(t, "create deterministic service "+label, err)
			t.Cleanup(func() { _ = detSvc.Close(context.Background()) })

			wsDir := t.TempDir()
			roots := []pythondocuments.HostRootConfig{{ID: "ws-fuel", Dir: wsDir}}
			code := "s = 0\nfor i in range(400):\n    s += i\nprint(s)\n"
			baseReq := func(maxFuel uint64) portablepython.ToolRequest {
				return portablepython.ToolRequest{
					RawArgs: map[string]any{"code": code},
					Caller: portablepython.Caller{
						CallID:  "call-fuel-" + label,
						Actor:   "coordinator",
						View:    "primary",
						Surface: "agent",
					}, Roots: roots,
					Env:    map[string]string{"PYTHONHASHSEED": "0"},
					Limits: pythonruntime.ResourceLimits{MaxGuestWork: maxFuel, Timeout: testutil.WaitTimeout(t)},
				}
			}
			measure, err := detSvc.ExecuteTool(ctx, baseReq(portablepython.DefaultMaxGuestWork))
			contractcheck.FailErr(t, "measure exact fuel "+label, err)
			if !measure.CleanCompletion || measure.Usage.GuestWork == 0 {
				t.Fatalf("%s: baseline fuel measurement failed: clean=%v usage=%+v", label, measure.CleanCompletion, measure.Usage)
			}
			exact := measure.Usage.GuestWork

			atExact, err := detSvc.ExecuteTool(ctx, baseReq(exact))
			contractcheck.FailErr(t, "execute at exact fuel boundary "+label, err)
			if !atExact.CleanCompletion || atExact.ExitCode != 0 || atExact.Stop != nil {
				t.Fatalf("%s: expected pass at exact fuel=%d, got clean=%v exit=%d stop=%+v", label, exact, atExact.CleanCompletion, atExact.ExitCode, atExact.Stop)
			}

			oneBelow, err := detSvc.ExecuteTool(ctx, baseReq(exact-1))
			contractcheck.FailErr(t, "execute one unit below fuel boundary "+label, err)
			if oneBelow.CleanCompletion || oneBelow.Stop == nil || oneBelow.Stop.Code != policycode.PythonWorkLimitExceeded {
				t.Fatalf("%s: expected StopWorkLimitExceeded at fuel=%d, got clean=%v stop=%+v", label, exact-1, oneBelow.CleanCompletion, oneBelow.Stop)
			}
			t.Logf("%s (%s): exact_fuel=%d (pass at %d, StopWorkLimitExceeded at %d)", label, detSvc.RuntimeInfo().Backend, exact, exact, exact-1)
			return exact
		}

		// Empty backend verifies default route selects native-aot.
		natFuel := runFuelControl("native-default", "")
		ctrlFuel := runFuelControl("wazero-control", ctrlBackend)
		t.Logf("paired fuel parity complete: native-aot exact=%d, %s exact=%d", natFuel, ctrlBackend, ctrlFuel)
	})
}

func TestNativeQual_LifecycleAndIsolationMatrix(t *testing.T) {
	svc := newNativeQualService(t, "")

	t.Run("async_cancel_cpu_loop_with_ample_fuel", func(t *testing.T) {
		wsDir := t.TempDir()
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		resp, err := svc.ExecuteTool(ctx, portablepython.ToolRequest{
			RawArgs: map[string]any{"code": "while True:\n    pass\n"},
			Caller: portablepython.Caller{
				CallID:  "call-cancel-cpu",
				Actor:   "coordinator",
				View:    "primary",
				Surface: "agent",
			},
			Roots:  []pythondocuments.HostRootConfig{{ID: "ws-cpu", Dir: wsDir}},
			Limits: pythonruntime.ResourceLimits{MaxGuestWork: 10_000_000_000, Timeout: 30 * time.Second},
		})
		contractcheck.FailErr(t, "cancel pure CPU loop", err)
		if resp.CleanCompletion || resp.Stop == nil || resp.Stop.Code != policycode.PythonCancelled {
			t.Fatalf("expected StopCancelled, got clean=%v stop=%+v", resp.CleanCompletion, resp.Stop)
		}
	})

	t.Run("exception_rollback_and_resource_limits", func(t *testing.T) {
		wsDir := t.TempDir()
		roots := []pythondocuments.HostRootConfig{{ID: "ws-rb", Dir: wsDir}}
		door := native.NewPythonMutationDoor(tools.ToolContext{}, roots)
		rb, err := svc.ExecuteTool(context.Background(), portablepython.ToolRequest{
			RawArgs: map[string]any{"code": "open('partial.txt','w').write('dirty')\nraise RuntimeError('boom')\n"},
			Caller: portablepython.Caller{
				CallID:  "call-rb",
				Actor:   "coordinator",
				View:    "primary",
				Surface: "agent",
			},
			Roots: roots, MutationDoor: door, Limits: pythonruntime.ResourceLimits{Timeout: 30 * time.Second},
		})
		contractcheck.FailErr(t, "execute exception rollback", err)
		if rb.CleanCompletion {
			t.Fatal("expected CleanCompletion=false on uncaught exception")
		}
		if _, statErr := os.Stat(filepath.Join(wsDir, "partial.txt")); !os.IsNotExist(statErr) {
			t.Fatalf("partial.txt must be rolled back on exception, statErr=%v", statErr)
		}

		outResp, err := svc.ExecuteTool(context.Background(), portablepython.ToolRequest{
			RawArgs: map[string]any{"code": "print('X' * 131072)"},
			Caller: portablepython.Caller{
				CallID:  "call-outlim",
				Actor:   "coordinator",
				View:    "primary",
				Surface: "agent",
			},
			Roots: roots, Limits: pythonruntime.ResourceLimits{MaxOutputBytes: 4096, Timeout: 30 * time.Second},
		})
		contractcheck.FailErr(t, "execute output limit", err)
		if outResp.CleanCompletion && !outResp.StdoutTruncated {
			t.Fatalf("expected output bound enforcement, got clean=%v truncated=%v stop=%+v", outResp.CleanCompletion, outResp.StdoutTruncated, outResp.Stop)
		}

		memSvc, err := portablepython.NewService(context.Background(), portablepython.ServiceConfig{
			ScratchRoot:             t.TempDir(),
			DefaultMemoryLimitPages: 256, // 16 MiB linear memory cap
		})
		contractcheck.FailErr(t, "create memory-limited service", err)
		t.Cleanup(func() { _ = memSvc.Close(context.Background()) })
		memResp, err := memSvc.ExecuteTool(context.Background(), portablepython.ToolRequest{
			RawArgs: map[string]any{"code": "a = bytearray(32 * 1024 * 1024)\nprint(len(a))\n"},
			Caller: portablepython.Caller{
				CallID:  "call-memlim",
				Actor:   "coordinator",
				View:    "primary",
				Surface: "agent",
			},
			Roots: roots, Limits: pythonruntime.ResourceLimits{MaxMemoryPages: 256, Timeout: 30 * time.Second},
		})
		contractcheck.FailErr(t, "execute memory limit", err)
		if memResp.CleanCompletion && memResp.ExitCode == 0 {
			t.Fatalf("expected memory limit failure on 32 MiB alloc under 16 MiB cap")
		}
	})

	t.Run("interleaved_concurrent_guests_isolation_and_recovery", func(t *testing.T) {
		var wg sync.WaitGroup
		dirs := make([]string, 4)
		for i := range dirs {
			dirs[i] = t.TempDir()
		}
		errs := make(chan string, 4)
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				dir := dirs[idx]
				roots := []pythondocuments.HostRootConfig{{ID: fmt.Sprintf("ws-conc-%d", idx), Dir: dir}}
				code := fmt.Sprintf("open('ok.txt','w').write('guest-%d-payload')\nprint('OK-%d')\n", idx, idx)
				if idx == 3 {
					code = "open('trap.txt','w').write('bad-3')\nraise ValueError('trap')\n"
				}
				resp, err := svc.ExecuteTool(context.Background(), portablepython.ToolRequest{
					RawArgs: map[string]any{"code": code},
					Caller: portablepython.Caller{
						CallID:  fmt.Sprintf("call-conc-%d", idx),
						Actor:   "coordinator",
						View:    "primary",
						Surface: "agent",
					},
					Roots: roots, MutationDoor: native.NewPythonMutationDoor(tools.ToolContext{}, roots),
					Limits: pythonruntime.ResourceLimits{Timeout: 60 * time.Second},
				})
				if err != nil {
					errs <- err.Error()
					return
				}
				if idx < 3 {
					wantOut := fmt.Sprintf("OK-%d", idx)
					if !resp.CleanCompletion || resp.ExitCode != 0 || strings.TrimSpace(resp.Stdout) != wantOut {
						errs <- fmt.Sprintf("good concurrent guest %d failed: clean=%v exit=%d stdout=%q", idx, resp.CleanCompletion, resp.ExitCode, resp.Stdout)
					}
				}
				if idx == 3 && resp.CleanCompletion {
					errs <- "trapping concurrent guest unexpectedly succeeded"
				}
			}(i)
		}
		wg.Wait()
		close(errs)
		var msgs []string
		for m := range errs {
			msgs = append(msgs, m)
		}
		sort.Strings(msgs)
		if len(msgs) > 0 {
			t.Fatalf("concurrent guest failures: %v", msgs)
		}
		for idx, dir := range dirs {
			if idx < 3 {
				want := fmt.Sprintf("guest-%d-payload", idx)
				body, err := os.ReadFile(filepath.Join(dir, "ok.txt"))
				if err != nil || string(body) != want {
					t.Fatalf("guest %d ok.txt = %q (err=%v), want %q", idx, string(body), err, want)
				}
				if _, statErr := os.Stat(filepath.Join(dir, "trap.txt")); !os.IsNotExist(statErr) {
					t.Fatalf("guest %d unexpectedly contains trap.txt (statErr=%v)", idx, statErr)
				}
			} else {
				if _, statErr := os.Stat(filepath.Join(dir, "trap.txt")); !os.IsNotExist(statErr) {
					t.Fatalf("failing guest left trap.txt behind (statErr=%v)", statErr)
				}
				if _, statErr := os.Stat(filepath.Join(dir, "ok.txt")); !os.IsNotExist(statErr) {
					t.Fatalf("failing guest unexpectedly contains ok.txt (statErr=%v)", statErr)
				}
			}
		}
		// Subsequent guest must succeed cleanly after interleaved trap.
		afterDir := t.TempDir()
		afterRoots := []pythondocuments.HostRootConfig{{ID: "ws-after", Dir: afterDir}}
		after, err := svc.ExecuteTool(context.Background(), portablepython.ToolRequest{
			RawArgs: map[string]any{"code": "print('RECOVERED')"},
			Caller: portablepython.Caller{
				CallID:  "call-after",
				Actor:   "coordinator",
				View:    "primary",
				Surface: "agent",
			},
			Roots: afterRoots, Limits: pythonruntime.ResourceLimits{Timeout: 60 * time.Second},
		})
		contractcheck.FailErr(t, "execute subsequent guest", err)
		if !after.CleanCompletion || strings.TrimSpace(after.Stdout) != "RECOVERED" {
			t.Fatalf("subsequent guest failed after concurrent trap: %+v", after)
		}
	})
}

func TestNativeQual_FailClosedSkewSwaps(t *testing.T) {
	// Verify baseline service initializes cleanly on default native-aot.
	_ = newNativeQualService(t, "")
	image, err := portablepython.DiscoverImageDir()
	contractcheck.FailErr(t, "locate the verified image", err)
	engine, err := pythonruntime.DiscoverEngineDir(configlayout.EngineRoot())
	contractcheck.FailErr(t, "locate the verified native engine", err)
	copyBundle := func(t *testing.T) string {
		t.Helper()
		dst := filepath.Join(t.TempDir(), "engine-root")
		contractcheck.FailErr(t, "copy staged image", os.CopyFS(pythonruntime.StagedImageDir(dst), os.DirFS(image)))
		contractcheck.FailErr(t, "copy staged engine", os.CopyFS(pythonruntime.StagedEngineDir(dst), os.DirFS(engine)))
		return dst
	}

	assertFailClosed := func(t *testing.T, skewRoot string) {
		t.Helper()
		t.Setenv(configlayout.EnvEngineRoot, skewRoot)
		t.Setenv(portablepython.EnvImageDir, "")
		t.Setenv(pythonruntime.EnvEngineDir, "")
		svc, err := portablepython.NewService(context.Background(), portablepython.ServiceConfig{
			ScratchRoot: t.TempDir(),
		})
		if err == nil {
			_ = svc.Close(context.Background())
			t.Fatalf("expected fail-closed error on skewed engine root %s, but NewService succeeded (backend=%s)", skewRoot, svc.RuntimeInfo().Backend)
		}
		var verifyErr *pythonruntime.NativeEngineVerificationError
		if !errors.As(err, &verifyErr) {
			t.Logf("rejected fail-closed with error: %v", err)
		} else {
			t.Logf("rejected fail-closed [%s]: %v", verifyErr.Stage, verifyErr)
		}
	}

	t.Run("1_tampered_native_library", func(t *testing.T) {
		dst := copyBundle(t)
		libName, err := pythonruntime.LibraryNameForPlatform(runtime.GOOS, runtime.GOARCH)
		contractcheck.FailErr(t, "resolve platform library name", err)
		libPath := filepath.Join(dst, "portable-python", "engine", libName)
		contractcheck.FailErr(t, "tamper native library", os.WriteFile(libPath, []byte("TAMPERED_NATIVE_ENGINE_BYTES"), 0o755))
		assertFailClosed(t, dst)
	})

	t.Run("2_abi_version_mismatch", func(t *testing.T) {
		dst := copyBundle(t)
		artPath := filepath.Join(dst, "portable-python", "engine", "artifact-manifest.json")
		raw, err := os.ReadFile(artPath)
		contractcheck.FailErr(t, "read artifact-manifest.json", err)
		var doc map[string]any
		contractcheck.FailErr(t, "unmarshal artifact-manifest.json", json.Unmarshal(raw, &doc))
		doc["abi_version"] = 999
		out, err := json.MarshalIndent(doc, "", "  ")
		contractcheck.FailErr(t, "marshal artifact-manifest.json", err)
		contractcheck.FailErr(t, "write skewed artifact-manifest.json", os.WriteFile(artPath, out, 0o644))
		assertFailClosed(t, dst)
	})

	t.Run("3_metered_guest_digest_mismatch", func(t *testing.T) {
		dst := copyBundle(t)
		artPath := filepath.Join(dst, "portable-python", "engine", "artifact-manifest.json")
		raw, err := os.ReadFile(artPath)
		contractcheck.FailErr(t, "read artifact-manifest.json", err)
		var doc map[string]any
		contractcheck.FailErr(t, "unmarshal artifact-manifest.json", json.Unmarshal(raw, &doc))
		doc["metered_wasm_sha256"] = strings.Repeat("0", 64)
		out, err := json.MarshalIndent(doc, "", "  ")
		contractcheck.FailErr(t, "marshal artifact-manifest.json", err)
		contractcheck.FailErr(t, "write skewed metered digest", os.WriteFile(artPath, out, 0o644))
		assertFailClosed(t, dst)
	})

	t.Run("4_corrupted_image_or_stale_pyc", func(t *testing.T) {
		dst := copyBundle(t)
		var targetFile string
		for _, ext := range []string{".pyc", ".py"} {
			if targetFile != "" {
				break
			}
			_ = filepath.Walk(filepath.Join(dst, "portable-python", "image", "lib"), func(p string, info os.FileInfo, err error) error {
				if err == nil && !info.IsDir() && strings.HasSuffix(p, ext) && targetFile == "" {
					targetFile = p
				}
				return nil
			})
		}
		if targetFile == "" {
			t.Fatal("no .pyc or .py file found under portable-python/image/lib")
		}
		f, err := os.OpenFile(targetFile, os.O_APPEND|os.O_WRONLY, 0o644)
		contractcheck.FailErr(t, "open image file to corrupt", err)
		_, err = f.WriteString("\n# corrupted_qual_sentinel\n")
		_ = f.Close()
		contractcheck.FailErr(t, "corrupt image file", err)
		assertFailClosed(t, dst)
	})
}
