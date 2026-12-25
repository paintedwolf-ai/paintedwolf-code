package toolhost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/httpevidence"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythonhttp"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/bundledpython"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/testutil/pyhttpfixture"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
)

func TestPythonTerminalAdmissionUsesRecordedOperationID(t *testing.T) {
	evidence := pythonadmission.NewMemoryEvidenceStore()
	for _, record := range []pythonadmission.AdmissionRecord{
		{OperationID: "first", Family: pythonruntime.EffectFilesystemRead, Operation: "open"},
		{OperationID: "second", Family: pythonruntime.EffectHTTP, Operation: "http.request"},
		{OperationID: "third", Family: pythonruntime.EffectFilesystemMetadata, Operation: "stat"},
	} {
		evidence.RecordAdmission(record)
	}
	for _, tc := range []struct {
		id, operation string
		http          bool
	}{
		{"first", "open", false},
		{"second", "http.request", true},
		{"third", "stat", false},
		{"missing", "", false},
	} {
		t.Run(tc.id, func(t *testing.T) {
			stop := pythonruntime.TerminalStop{OperationID: tc.id, Code: policycode.CommandEffectNotAllowed}
			facts := pythonTerminalRejectionForTurn(&portablepython.ToolResponse{Stop: &stop, AdmissionEvidence: evidence}, tools.ToolContext{}, nil).Data
			operation, hasOperation := facts["stopped_operation"]
			http, hasHTTP := facts["python_http_request"]
			if tc.operation == "" {
				if hasOperation || hasHTTP {
					t.Fatal("unmatched stop acquired operation facts")
				}
				return
			}
			if operation != tc.operation || http != tc.http {
				t.Fatalf("record %s returned operation %v, HTTP %v", tc.id, operation, http)
			}
		})
	}
}

// bundledPythonService opens the bundled Python for a test that cannot run
// without it.
func bundledPythonService(t *testing.T) *portablepython.Service {
	t.Helper()
	svc, err := portablepython.NewService(t.Context(), portablepython.ServiceConfig{ScratchRoot: t.TempDir()})
	if err != nil {
		_, lookup := portablepython.DiscoverImageDir()
		bundledpython.Missing(t, lookup == nil, err)
	}
	t.Cleanup(func() { testutil.FailErr(t, "close bundled Python", svc.Close(context.WithoutCancel(t.Context()))) })
	return svc
}

func TestPythonGuestStoppedOperationAtEntries(t *testing.T) {
	svc := bundledPythonService(t)
	for _, probe := range []struct {
		name, statement, operation string
		http                       bool
	}{
		{"http", "import requests; requests.get('https://example.invalid/')", "http.request", true},
		{"filesystem", "open('blocked.txt', 'w')", "open", false},
	} {
		t.Run(probe.name, func(t *testing.T) {
			var direct *toolrejection.ToolReject
			f := programtest.New(t, programtest.Options{Context: func(_ string, tc *tools.ToolContext) {
				tc.Source.ReadOnly = true
				tc.Effects.ReportTerminalStop = func(stop *toolrejection.ToolReject) { direct = stop }
			}})
			runner := &portablePythonRunner{service: svc, boundary: f.Boundary}
			f.Runtime.PortablePython = runner
			const read = "with open('input.txt') as source: assert source.read() == 'fixture'"
			testutil.FailErr(t, "seed readable file", os.WriteFile(filepath.Join(f.Dir, "input.txt"), []byte("fixture"), 0o600))
			_, err := f.Invoke(t, t.Context(), "python", map[string]any{"code": read + "\n" + probe.statement}, runner.Run)
			testutil.FailErr(t, "invoke direct Python", err)
			if direct == nil || direct.Code.String() != policycode.CommandEffectNotAllowed.String() || direct.Data["stopped_operation"] != probe.operation || direct.Data["python_http_request"] != probe.http {
				t.Fatalf("direct Python misclassified %s stop: %v", probe.name, direct)
			}
			test := "def test_operation():\n    " + read + "\n    " + probe.statement + "\n"
			testutil.FailErr(t, "seed pytest case", os.WriteFile(filepath.Join(f.Dir, "test_stop.py"), []byte(test), 0o600))
			raw, err := f.Call(t, t.Context(), "pytest -q test_stop.py")
			testutil.FailErr(t, "invoke managed pytest", err)
			var out command.ProgramOutcome
			testutil.FailErr(t, "decode managed pytest outcome", json.Unmarshal([]byte(raw), &out))
			if out.Refusal == nil || out.Refusal.Code != policycode.CommandEffectNotAllowed.String() || out.Refusal.Details["python_http_request"] != probe.http {
				t.Fatalf("managed pytest misclassified %s stop: %v", probe.name, out.Refusal)
			}
		})
	}
}

type br09PythonSurfaceCase struct {
	id              string
	workersInFlight int
	resultsPending  int
	directReturns   bool
}

func TestBR09PythonReadOnlyAuthorityAndTypedRefusalOnCoordinatingSurfaces(t *testing.T) {
	ctx := t.Context()
	var svc *portablepython.Service
	if imageDir, err := portablepython.DiscoverImageDir(); err == nil {
		cfg := portablepython.ServiceConfig{
			ImageDir:    imageDir,
			ScratchRoot: t.TempDir(),
		}
		if strings.TrimSpace(os.Getenv(pythonruntime.EnvEngineDir)) == "" {
			cfg.Backend = pythonruntime.BackendWazeroCompiler
		}
		svc, err = portablepython.NewService(ctx, cfg)
		testutil.FailErr(t, "open portable Python service", err)
		t.Cleanup(func() { testutil.FailErr(t, "close portable Python service", svc.Close(context.WithoutCancel(ctx))) })
	} else if bundledpython.Required() {
		bundledpython.Missing(t, false, err)
	}

	rt, err := NewRuntime(RuntimeConfig{
		ConfigRoot:     configlayout.FindModuleRoot(),
		Catalog:        extpackstest.StockCatalog(t),
		PortablePython: svc,
	})
	testutil.FailErr(t, "construct toolhost runtime", err)

	surfCatalog, err := surfacecatalog.Load()
	testutil.FailErr(t, "load surface catalog", err)

	surfaces := []br09PythonSurfaceCase{
		{surface.SurfaceImplementDispatch, 2, 0, true},
		{surface.SurfaceImplementPark, 1, 0, true},
		{surface.SurfaceImplementOverlayReview, 1, 1, true},
	}

	var receipt strings.Builder
	receipt.WriteString("# BR09 Python Read-Only Authority & Typed Refusal Receipt\n\n")
	if svc != nil {
		receipt.WriteString("- Portable Python live guest execution: **ENABLED** (real WASI/native image)\n\n")
	} else {
		receipt.WriteString("- Portable Python live guest execution: **SKIPPED** (image not discovered on host; ProgramSurface + AdmissionObserver + OAR refusal verified)\n\n")
	}

	for _, sc := range surfaces {
		t.Run(sc.id, func(t *testing.T) {
			assertBR09PythonSurfaceReadOnlyAndRefusal(t, rt, surfCatalog, svc != nil, sc, &receipt)
		})
	}

	if receiptPath := strings.TrimSpace(os.Getenv("BR09_PYTHON_RECEIPT_PATH")); receiptPath != "" {
		testutil.FailErr(t, "mkdir python receipt dir", os.MkdirAll(filepath.Dir(receiptPath), 0o755))
		testutil.FailErr(t, "write python receipt", os.WriteFile(receiptPath, []byte(receipt.String()), 0o644))
	}
}

func assertBR09PythonSurfaceReadOnlyAndRefusal(
	t *testing.T,
	rt *Runtime,
	surfCatalog surfacecatalog.Catalog,
	livePython bool,
	sc br09PythonSurfaceCase,
	receipt *strings.Builder,
) {
	t.Helper()
	ctx := t.Context()
	spec, err := surfCatalog.Surface(sc.id)
	testutil.FailErr(t, "load surface "+sc.id, err)
	floor := spec.FloorTools()
	if !slices.Contains(floor, "command") || !slices.Contains(floor, "python") {
		t.Fatalf("%s floor = %v, want both command and python", sc.id, floor)
	}

	ps, err := rt.Executor.Metadata.FreezeProgramSurface(ctx, platform.ToolFilter{
		ProfileID: toolcontract.CoordinatorProfileID,
		SurfaceID: sc.id,
	}, nil)
	testutil.FailErr(t, "FreezeProgramSurface("+sc.id+")", err)
	if !ps.AllowsEffects(pyEffectReadOnly) {
		t.Fatalf("%s ProgramSurface must allow read_only", sc.id)
	}
	for _, denied := range []struct {
		name   string
		effect toolcontract.CommandEffects
	}{
		{"mutation", pyEffectMutation},
		{"network_egress", pyEffectNetwork},
		{"external_exec", pyEffectExternalExec},
	} {
		if ps.AllowsEffects(denied.effect) {
			t.Fatalf("%s ProgramSurface must deny %s", sc.id, denied.name)
		}
	}

	wsDir := t.TempDir()
	testutil.FailErr(t, "seed input.txt", os.WriteFile(filepath.Join(wsDir, "input.txt"), []byte("fixture-read-only\n"), 0o600))

	baseTC := tools.ToolContext{
		Identity: tools.InvocationIdentity{
			SessionID:  "sess-br09-py-" + sc.id,
			Agent:      toolcontract.CoordinatorProfileID,
			ToolCallID: "call-br09-py-" + sc.id,
		},
		Turn: tools.InvocationTurn{
			TurnSurfaceID:     sc.id,
			WorkersInFlight:   sc.workersInFlight,
			ResultsPending:    sc.resultsPending,
			DirectWorkReturns: sc.directReturns,
		},
		Source: tools.InvocationSource{
			ActiveRootID: "root-main",
			Roots: []projectroot.RootRef{{
				ID:    "root-main",
				Label: "main",
				Path:  wsDir,
			}},
			// Only the surface limits effects here.
			ReadOnly: false,
			AskMode:  false,
		},
	}

	toolstest.OfferNative(t, &baseTC.Turn, floor...)
	req, _ := buildPortablePythonRequest(ctx, rt.Boundary, pythonhttp.HTTPAuthority{}, rt.Executor.Secrets, baseTC, "python", false)
	if !req.ReadOnly {
		t.Fatalf("%s buildPortablePythonRequest ReadOnly = false, want true", sc.id)
	}
	if req.AllowedEffects == nil || req.AllowedEffects.AllowMutation || req.AllowedEffects.AllowNetworkEgress || req.AllowedEffects.AllowExternalExec {
		t.Fatalf("%s AllowedEffects = %+v, want all false (read-only)", sc.id, req.AllowedEffects)
	}
	for _, r := range req.Roots {
		if !r.ReadOnly {
			t.Fatalf("%s root %q ReadOnly = false, want true", sc.id, r.ID)
		}
	}

	// Verify AdmissionObserver admits filesystem read and stops write, HTTP, and subprocess.
	newObs := func() *pythonadmission.AdmissionObserver {
		return pythonadmission.NewAdmissionObserver(pythonadmission.ObserverConfig{
			ExecutionID:    "exec-" + sc.id,
			CallID:         baseTC.Identity.ToolCallID,
			Actor:          baseTC.Identity.Agent,
			Surface:        sc.id,
			ReadOnly:       req.ReadOnly,
			AllowedEffects: req.AllowedEffects,
			Policy:         req.Policy,
		})
	}
	dec, err := newObs().Admit(ctx, pythonruntime.ReachedOperation{
		Family:    pythonruntime.EffectFilesystemRead,
		Operation: "open",
		Target:    pythonruntime.CanonicalTarget{RootID: "root-main", RelPath: "input.txt"},
	})
	testutil.FailErr(t, sc.id+" read admit", err)
	if dec.Kind != pythonruntime.DecisionAllow {
		t.Fatalf("%s read admission = %+v, want DecisionAllow", sc.id, dec)
	}
	for _, op := range []pythonruntime.ReachedOperation{
		{Family: pythonruntime.EffectFilesystemWrite, Operation: "open", Target: pythonruntime.CanonicalTarget{RootID: "root-main", RelPath: "blocked.txt"}},
		{Family: pythonruntime.EffectHTTP, Operation: "http.request"},
		{Family: pythonruntime.EffectSubprocess, Operation: "subprocess"},
	} {
		dec, err := newObs().Admit(ctx, op)
		testutil.FailErr(t, sc.id+" "+string(op.Family)+" admit", err)
		if dec.Kind != pythonruntime.DecisionStop || dec.Stop == nil || dec.Stop.Code != policycode.CommandEffectNotAllowed {
			t.Fatalf("%s %s admission = %+v, want StopEffectNotAllowed", sc.id, op.Family, dec)
		}
		mapped := pythonTerminalRejectionForTurn(&portablepython.ToolResponse{Stop: dec.Stop}, baseTC, nil)
		if mapped.Code != policycode.CoordinatorOrchestrateWriteDenied {
			t.Fatalf("%s %s mapped code = %q, want COORDINATOR_ORCHESTRATE_WRITE_DENIED", sc.id, op.Family, mapped.Code)
		}
		if mapped.Data["workers_in_flight"] != sc.workersInFlight ||
			mapped.Data["results_pending"] != sc.resultsPending ||
			mapped.Data["direct_work_returns"] != sc.directReturns ||
			mapped.Data["turn_surface"] != sc.id {
			t.Fatalf("%s %s mapped facts = %+v", sc.id, op.Family, mapped.Data)
		}
	}

	fmt.Fprintf(receipt, "## Surface `%s`\n\n", sc.id)
	fmt.Fprintf(receipt, "- **Floor tools:** `%s`\n", strings.Join(floor, "`, `"))
	fmt.Fprintf(receipt, "- **Command effects:** `%v`\n", spec.CommandEffects)
	fmt.Fprintf(receipt, "- **Live facts:** `workers_in_flight=%d`, `results_pending=%d`, `direct_work_returns=%v`\n\n",
		sc.workersInFlight, sc.resultsPending, sc.directReturns)

	if livePython {
		assertBR09LivePythonOnCoordinatingSurface(t, rt, sc.id, wsDir, baseTC, receipt)
	}
}

func assertBR09LivePythonOnCoordinatingSurface(
	t *testing.T,
	rt *Runtime,
	surfaceID, wsDir string,
	baseTC tools.ToolContext,
	receipt *strings.Builder,
) {
	t.Helper()
	ctx := t.Context()

	// 1. Read-only python admitted through full Executor.Invoke boundary.
	readTC := baseTC
	readTC.Effects.Out = &tools.ToolInvocationOut{}
	rawRead, err := rt.Executor.Invoke(ctx, "python", map[string]any{
		"code": `with open("input.txt") as f: print(f.read().strip())`,
	}, readTC)
	testutil.FailErr(t, surfaceID+" read-only python", err)
	var readResp portablepython.ToolResponse
	testutil.FailErr(t, surfaceID+" decode read-only response", json.Unmarshal([]byte(rawRead), &readResp))
	if !readResp.CleanCompletion || !strings.Contains(readResp.Stdout, "fixture-read-only") {
		t.Fatalf("%s read-only python unexpected response: %+v", surfaceID, readResp)
	}
	fmt.Fprintf(receipt, "### Read-only python (admitted)\n\n```\n%s\n```\n\n", strings.TrimSpace(readResp.Stdout))

	// 2. Mutating python refused with COORDINATOR_ORCHESTRATE_WRITE_DENIED + live facts.
	mutTC := baseTC
	mutTC.Effects.Out = &tools.ToolInvocationOut{}
	_, mutErr := rt.Executor.Invoke(ctx, "python", map[string]any{
		"code": `open("blocked.txt", "w").write("should-not-write")`,
	}, mutTC)
	if mutErr == nil {
		t.Fatalf("%s mutating python must be refused", surfaceID)
	}
	if _, statErr := os.Stat(filepath.Join(wsDir, "blocked.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("%s blocked.txt must not exist after refusal, statErr=%v", surfaceID, statErr)
	}
	if !strings.Contains(mutErr.Error(), "COORDINATOR_ORCHESTRATE_WRITE_DENIED") {
		t.Fatalf("%s mutating python error = %q, want COORDINATOR_ORCHESTRATE_WRITE_DENIED", surfaceID, mutErr.Error())
	}
	fmt.Fprintf(receipt, "### Mutating python (refused)\n\n```text\n%s\n```\n\n", strings.TrimSpace(mutErr.Error()))

	// 3. Network-egress python refused with COORDINATOR_ORCHESTRATE_WRITE_DENIED + live facts.
	egressTC := baseTC
	egressTC.Effects.Out = &tools.ToolInvocationOut{}
	_, egressErr := rt.Executor.Invoke(ctx, "python", map[string]any{
		"code": `import requests; requests.get("https://example.invalid/")`,
	}, egressTC)
	if egressErr == nil {
		t.Fatalf("%s egress python must be refused", surfaceID)
	}
	if !strings.Contains(egressErr.Error(), "COORDINATOR_ORCHESTRATE_WRITE_DENIED") {
		t.Fatalf("%s egress python error = %q, want COORDINATOR_ORCHESTRATE_WRITE_DENIED", surfaceID, egressErr.Error())
	}
	fmt.Fprintf(receipt, "### Network-egress python (refused)\n\n```text\n%s\n```\n\n", strings.TrimSpace(egressErr.Error()))
}

func TestPythonManagedHTTPStopFacts(t *testing.T) {
	hops := httpevidence.RedirectHops{{Status: 307, URL: "https://example.org/start", Location: "https://example.org/next"}}
	wantHops := []any{map[string]any{"status": 307, "url": "https://example.org/start", "location": "https://example.org/next"}}
	refs := []string{"{{paintedwolf-secret:00000000-0000-4000-8000-000000000001}}"}
	for _, tc := range []struct {
		name string
		stop pythonruntime.TerminalStop
		want map[string]any
	}{
		{"protected redirect", pythonruntime.TerminalStop{Code: policycode.HttpRequestFailed, Redirects: hops, RedirectSecretReferences: refs}, map[string]any{"redirects": wantHops, "redirect_secret_references": refs}},
		{"outside slot", pythonruntime.TerminalStop{Code: policycode.SecretReferenceOutsideSink, SecretRequestPosition: "json_key"}, map[string]any{"secret_request_position": "json_key"}},
		{"unrelated stop", pythonruntime.TerminalStop{Code: policycode.CommandRevisionConflict}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reject := pythonTerminalRejectionForTurn(&portablepython.ToolResponse{Stop: &tc.stop}, tools.ToolContext{}, nil)
			if reject.Code.String() != tc.stop.Code.String() || reject.Data["python_guest"] != true {
				t.Fatal("terminal refusal lost its code or Python provenance")
			}
			for _, key := range []string{"redirects", "redirect_secret_references", "secret_request_position"} {
				want, expected := tc.want[key]
				got, present := reject.Data[key]
				if present != expected || !reflect.DeepEqual(got, want) {
					t.Errorf("incorrect direct Python refusal field %s", key)
				}
			}
		})
	}
}

func TestWorkerHTTPFailureMatchesPythonOwner(t *testing.T) {
	evidence := pythonadmission.NewMemoryEvidenceStore()
	evidence.RecordAdmission(pythonadmission.AdmissionRecord{OperationID: "request-1", Family: pythonruntime.EffectHTTP, Operation: "http.request"})
	response := &portablepython.ToolResponse{
		ExecutionID: "worker-execution", Backend: pythonruntime.BackendNativeAOT, ExitCode: 1, AdmissionEvidence: evidence,
		Stop: &pythonruntime.TerminalStop{OperationID: "request-1", Code: policycode.HttpRequestFailed, Reason: "response ended before completion"},
	}
	got := pythonTerminalRejectionForTurn(response, tools.ToolContext{}, nil)
	if !reflect.DeepEqual(got, pyhttpfixture.WorkerHTTPFailure()) {
		t.Fatalf("worker render fixture differs from direct Python terminal observation: %+v", got)
	}
}

func TestPythonEffectsCountWhatIsKnown(t *testing.T) {
	t.Parallel()
	published := []pythonruntime.PublishedChange{{Operation: "write"}}
	failure := errors.New("write failed")
	for _, tc := range []struct {
		name                 string
		settlement           *pythonruntime.SettlementReport
		request              *pythonadmission.HTTPRecord
		temp                 bool
		completed, uncertain int64
	}{
		{name: "nothing"},
		{name: "published", settlement: &pythonruntime.SettlementReport{Published: published}, completed: 1},
		{name: "conflict after a file", settlement: &pythonruntime.SettlementReport{Published: published, Conflicts: []pythonruntime.RevisionConflict{{}}, PartialFailure: failure}, completed: 1},
		{name: "failed write", settlement: &pythonruntime.SettlementReport{PartialFailure: failure, Failed: []pythonruntime.FailedChange{{Reason: pythonruntime.FileChangeUnresolved}}}, uncertain: 1},
		{name: "answered request", request: &pythonadmission.HTTPRecord{Status: 200, EffectCertainty: toolcontract.EffectCompleted}, completed: 1},
		{name: "refused request", request: &pythonadmission.HTTPRecord{Error: "denied", EffectCertainty: toolcontract.EffectNone}},
		{name: "unanswered request", request: &pythonadmission.HTTPRecord{Error: "reset", EffectCertainty: toolcontract.EffectUnknown}, uncertain: 1},
		{name: "request without a certainty", request: &pythonadmission.HTTPRecord{Status: 200}, uncertain: 1},
		{name: "request with an unknown certainty", request: &pythonadmission.HTTPRecord{EffectCertainty: "later"}, uncertain: 1},
		{name: "shared temp", temp: true, completed: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			resp := &portablepython.ToolResponse{Settlement: tc.settlement, SharedTempChanged: tc.temp, AdmissionEvidence: pythonadmission.NewMemoryEvidenceStore()}
			if tc.request != nil {
				resp.AdmissionEvidence.RecordHTTP(*tc.request)
			}
			if completed, uncertain := pythonEffects(resp); completed != tc.completed || uncertain != tc.uncertain {
				t.Fatalf("completed %d uncertain %d, want %d and %d", completed, uncertain, tc.completed, tc.uncertain)
			}
		})
	}
}
