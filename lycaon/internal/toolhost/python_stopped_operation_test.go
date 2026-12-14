package toolhost

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythonhttp"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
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
			stop := pythonruntime.TerminalStop{OperationID: tc.id, Code: pythonruntime.StopEffectNotAllowed}
			facts := pythonTerminalRejectionForTurn(&portablepython.ToolResponse{Stop: &stop, AdmissionEvidence: evidence}, tools.ToolContext{}).Data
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

func TestPythonGuestStoppedOperationAtEntries(t *testing.T) {
	if os.Getenv(portablepython.EnvImageDir) == "" && os.Getenv(pythonruntime.EnvEngineDir) == "" && os.Getenv("PW_REQUIRE_NATIVE_QUAL") != "1" {
		t.Skip("native Python qualification requires the staged image and engine")
	}
	svc, err := portablepython.NewService(t.Context(), portablepython.ServiceConfig{ScratchRoot: t.TempDir()})
	testutil.FailErr(t, "open portable Python", err)
	t.Cleanup(func() { testutil.FailErr(t, "close portable Python", svc.Close(t.Context())) })
	for _, probe := range []struct {
		name, statement, operation string
		http                       bool
	}{
		{"http", "import requests; requests.get('https://example.invalid/')", "http.request", true},
		{"filesystem", "open('blocked.txt', 'w')", "open", false},
	} {
		t.Run(probe.name, func(t *testing.T) {
			f := programtest.New(t, programtest.Options{Context: func(_ string, tc *tools.ToolContext) {
				tc.Source.ReadOnly = true
			}})
			runner := &PortablePythonRunner{service: svc, boundary: f.Boundary}
			f.Runtime.PortablePython = runner
			const read = "with open('input.txt') as source: assert source.read() == 'fixture'"
			testutil.FailErr(t, "seed readable file", os.WriteFile(filepath.Join(f.Dir, "input.txt"), []byte("fixture"), 0o600))
			raw, err := f.CallArgs(t, t.Context(), map[string]any{"command": "python3 - <<'PY'\n" + read + "\n" + probe.statement + "\nPY", "python_runtime": "bundled"})
			testutil.FailErr(t, "run bundled Python", err)
			var stage command.ProgramOutcome
			testutil.FailErr(t, "decode bundled Python refusal", json.Unmarshal([]byte(raw), &stage))
			if stage.Refusal == nil || stage.Refusal.Code != string(pythonruntime.StopEffectNotAllowed) || stage.Refusal.Details["stopped_operation"] != probe.operation || stage.Refusal.Details["python_http_request"] != probe.http {
				t.Fatalf("bundled Python misclassified %s stop: %+v", probe.name, stage.Refusal)
			}
			test := "def test_operation():\n    " + read + "\n    " + probe.statement + "\n"
			testutil.FailErr(t, "seed pytest case", os.WriteFile(filepath.Join(f.Dir, "test_stop.py"), []byte(test), 0o600))
			raw, err = f.Call(t, t.Context(), "pytest -q test_stop.py")
			testutil.FailErr(t, "invoke managed pytest", err)
			var out command.ProgramOutcome
			testutil.FailErr(t, "decode managed pytest outcome", json.Unmarshal([]byte(raw), &out))
			if out.Refusal == nil || out.Refusal.Code != string(pythonruntime.StopEffectNotAllowed) || out.Refusal.Details["stopped_operation"] != probe.operation || out.Refusal.Details["python_http_request"] != probe.http {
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
	requireNative := os.Getenv("PW_REQUIRE_NATIVE_QUAL") == "1"
	var svc *portablepython.Service
	imageDir, discoverErr := portablepython.DiscoverImageDir()
	if discoverErr != nil {
		if requireNative {
			t.Fatalf("PW_REQUIRE_NATIVE_QUAL=1 requires staged Portable Python image: %v", discoverErr)
		}
	} else {
		cfg := portablepython.ServiceConfig{
			ImageDir:    imageDir,
			ScratchRoot: t.TempDir(),
		}
		if requireNative {
			cfg.Backend = pythonruntime.BackendNativeAOT
		} else if strings.TrimSpace(os.Getenv(pythonruntime.EnvEngineDir)) == "" && strings.TrimSpace(os.Getenv("LYCAON_ENGINE_ROOT")) == "" {
			cfg.Backend = pythonruntime.BackendWazeroCompiler
		}
		var err error
		svc, err = portablepython.NewService(ctx, cfg)
		testutil.FailErr(t, "open portable Python service", err)
		if requireNative && svc.RuntimeInfo().Backend != pythonruntime.BackendNativeAOT {
			t.Fatalf("PW_REQUIRE_NATIVE_QUAL=1 backend = %q, want %q", svc.RuntimeInfo().Backend, pythonruntime.BackendNativeAOT)
		}
		t.Cleanup(func() { testutil.FailErr(t, "close portable Python service", svc.Close(ctx)) })
	}

	rt, err := NewRuntime(RuntimeConfig{
		ConfigRoot:     configlayout.FindModuleRoot(),
		Catalog:        extpackstest.StockCatalog(t),
		PortablePython: svc,
	})
	testutil.FailErr(t, "construct toolhost runtime", err)
	fixture := programtest.New(t, programtest.Options{})
	original := fixture.Runtime
	testutil.FailErr(t, "compose program services", rt.Commands.SetProgramServices(ProgramServices{
		Recorder:       fixture.Recorder,
		Blobs:          original.Blobs,
		Projector:      original.Projector,
		Progress:       original.Progress,
		Sessions:       original.Sessions,
		Provenance:     original.Provenance,
		SourceObserver: original.SourceObserver,
	}))
	rt.Commands.SetBackgroundRegistry(fixture.Background)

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
			assertBR09PythonSurfaceReadOnlyAndRefusal(t, rt, surfCatalog, fixture.Session, fixture.Recorder, svc != nil, sc, &receipt)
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
	sessionID string,
	recorder *invocation.SQLRecorder,
	livePython bool,
	sc br09PythonSurfaceCase,
	receipt *strings.Builder,
) {
	t.Helper()
	ctx := t.Context()
	spec, err := surfCatalog.Surface(sc.id)
	testutil.FailErr(t, "load surface "+sc.id, err)
	floor := spec.FloorTools()
	if !slices.Contains(floor, "command") || slices.Contains(floor, "python") {
		t.Fatalf("%s floor = %v, want command without retired standalone python", sc.id, floor)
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
			ProjectID:  testdbseed.DefaultProjectID,
			SessionID:  sessionID,
			Agent:      toolcontract.CoordinatorProfileID,
			ToolCallID: "call-br09-py-" + sc.id,
		},
		Turn: tools.InvocationTurn{
			TurnSurfaceID:        sc.id,
			TurnOfferedToolNames: append([]string(nil), floor...),
			WorkersInFlight:      sc.workersInFlight,
			ResultsPending:       sc.resultsPending,
			DirectWorkReturns:    sc.directReturns,
		},
		Source: tools.InvocationSource{
			ActiveRootID: "root-main",
			Roots: []projectroot.RootRef{{
				ID:    "root-main",
				Label: "main",
				Path:  wsDir,
			}},
			// Deliberately false so enforcement MUST come from surface command_effects!
			ReadOnly: false,
			AskMode:  false,
		},
		Host: tools.InvocationHost{
			SessionOutputDir:  t.TempDir(),
			SessionScratchDir: t.TempDir(),
		},
	}

	req := buildPortablePythonRequest(ctx, rt.Boundary, pythonhttp.HTTPAuthority{}, rt.Executor.Secrets, baseTC, "command", false)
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
			AllowedRoots:   []string{"root-main"},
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
		if dec.Kind != pythonruntime.DecisionStop || dec.Stop == nil || dec.Stop.Code != pythonruntime.StopEffectNotAllowed {
			t.Fatalf("%s %s admission = %+v, want StopEffectNotAllowed", sc.id, op.Family, dec)
		}
		mapped := pythonTerminalRejectionForTurn(&portablepython.ToolResponse{Stop: dec.Stop}, baseTC)
		if mapped.Code != "COORDINATOR_ORCHESTRATE_WRITE_DENIED" {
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
		assertBR09LivePythonOnCoordinatingSurface(t, rt, recorder, sc, wsDir, baseTC, receipt)
	}
}

func assertBR09TypedCommandRefusal(t *testing.T, label string, sc br09PythonSurfaceCase, raw string, err error) string {
	t.Helper()
	var reject *toolrejection.ToolReject
	if errors.As(err, &reject) {
		if reject.Code != "COORDINATOR_ORCHESTRATE_WRITE_DENIED" {
			t.Fatalf("%s %s reject.Code = %q, want COORDINATOR_ORCHESTRATE_WRITE_DENIED", sc.id, label, reject.Code)
		}
		if reject.Data["turn_surface"] != sc.id ||
			reject.Data["workers_in_flight"] != sc.workersInFlight ||
			reject.Data["results_pending"] != sc.resultsPending ||
			reject.Data["direct_work_returns"] != sc.directReturns {
			t.Fatalf("%s %s reject.Data = %+v, want surface=%q workers=%d results=%d direct=%v",
				sc.id, label, reject.Data, sc.id, sc.workersInFlight, sc.resultsPending, sc.directReturns)
		}
		return reject.Code
	}
	if err == nil && strings.TrimSpace(raw) != "" {
		var outcome command.ProgramOutcome
		if decodeErr := json.Unmarshal([]byte(raw), &outcome); decodeErr == nil && outcome.StopCode == "COORDINATOR_ORCHESTRATE_WRITE_DENIED" {
			return outcome.StopCode
		}
	}
	t.Fatalf("%s %s expected typed COORDINATOR_ORCHESTRATE_WRITE_DENIED refusal, got raw=%q err=%T (%v)", sc.id, label, raw, err, err)
	return ""
}

func assertBR09LivePythonOnCoordinatingSurface(
	t *testing.T,
	rt *Runtime,
	recorder *invocation.SQLRecorder,
	sc br09PythonSurfaceCase,
	wsDir string,
	baseTC tools.ToolContext,
	receipt *strings.Builder,
) {
	t.Helper()
	ctx := t.Context()
	surfaceID := sc.id
	contract, _ := toolcontract.Lookup("command")
	invokeCommand := func(suffix string, args map[string]any) (string, error) {
		t.Helper()
		tc := baseTC
		tc.Identity.ToolCallID = baseTC.Identity.ToolCallID + "-" + suffix
		tc.Effects.Out = &tools.ToolInvocationOut{}
		parent, err := recorder.Begin(ctx, invocation.Start{
			ProjectID:  tc.Identity.ProjectID,
			SessionID:  tc.Identity.SessionID,
			ToolCallID: tc.Identity.ToolCallID,
			ToolName:   "command",
			Args:       args,
			Contract:   contract,
		})
		testutil.FailErr(t, surfaceID+" begin receipt "+suffix, err)
		tc.Invocation.ID = parent.ID
		return rt.Executor.Invoke(ctx, "command", args, tc)
	}

	// 1. Read-only bundled python stage admitted through full Executor.Invoke boundary.
	rawRead, err := invokeCommand("read", map[string]any{
		"command":        `python3 -c 'with open("input.txt") as f: print(f.read().strip())'`,
		"python_runtime": "bundled",
	})
	testutil.FailErr(t, surfaceID+" read-only python", err)
	var readResp command.ProgramOutcome
	testutil.FailErr(t, surfaceID+" decode read-only response", json.Unmarshal([]byte(rawRead), &readResp))
	if readResp.Status != 0 || !strings.Contains(readResp.Stdout, "fixture-read-only") {
		t.Fatalf("%s read-only python unexpected response: %+v", surfaceID, readResp)
	}
	fmt.Fprintf(receipt, "### Read-only python (admitted)\n\n```\n%s\n```\n\n", strings.TrimSpace(readResp.Stdout))

	// 2. Mutating bundled python stage refused with COORDINATOR_ORCHESTRATE_WRITE_DENIED + live facts.
	mutRaw, mutErr := invokeCommand("mut", map[string]any{
		"command":        `python3 -c 'open("blocked.txt", "w").write("should-not-write")'`,
		"python_runtime": "bundled",
	})
	if _, statErr := os.Stat(filepath.Join(wsDir, "blocked.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("%s blocked.txt must not exist after refusal, statErr=%v", surfaceID, statErr)
	}
	mutCode := assertBR09TypedCommandRefusal(t, "mutating python", sc, mutRaw, mutErr)
	fmt.Fprintf(receipt, "### Mutating python (refused)\n\n```text\ncode=%s blocked.txt=absent\n```\n\n", mutCode)

	// 3. Network-egress bundled python stage refused with COORDINATOR_ORCHESTRATE_WRITE_DENIED + live facts.
	egressRaw, egressErr := invokeCommand("egress", map[string]any{
		"command":        `python3 -c 'import requests; requests.get("https://example.invalid/")'`,
		"python_runtime": "bundled",
	})
	egressCode := assertBR09TypedCommandRefusal(t, "egress python", sc, egressRaw, egressErr)
	fmt.Fprintf(receipt, "### Network-egress python (refused)\n\n```text\ncode=%s\n```\n\n", egressCode)
}
