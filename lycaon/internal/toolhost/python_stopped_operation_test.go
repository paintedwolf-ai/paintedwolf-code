package toolhost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonhttp"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolfeedback"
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
			if direct == nil || direct.Code != string(pythonruntime.StopEffectNotAllowed) || direct.Data["stopped_operation"] != probe.operation || direct.Data["python_http_request"] != probe.http {
				t.Fatalf("direct Python misclassified %s stop: %v", probe.name, direct)
			}
			test := "def test_operation():\n    " + read + "\n    " + probe.statement + "\n"
			testutil.FailErr(t, "seed pytest case", os.WriteFile(filepath.Join(f.Dir, "test_stop.py"), []byte(test), 0o600))
			raw, err := f.Call(t, t.Context(), "pytest -q test_stop.py")
			testutil.FailErr(t, "invoke managed pytest", err)
			var out command.ProgramOutcome
			testutil.FailErr(t, "decode managed pytest outcome", json.Unmarshal([]byte(raw), &out))
			if out.Refusal == nil || out.Refusal.Code != string(pythonruntime.StopEffectNotAllowed) || out.Refusal.Details["python_http_request"] != probe.http {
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
		if err == nil {
			t.Cleanup(func() { testutil.FailErr(t, "close portable Python service", svc.Close(ctx)) })
		} else if os.Getenv("PW_REQUIRE_NATIVE_QUAL") == "1" {
			testutil.FailErr(t, "open portable Python service", err)
		}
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
	}

	req := buildPortablePythonRequest(ctx, rt.Boundary, pythonhttp.HTTPAuthority{}, rt.Executor.Secrets, baseTC, "python", false)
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

func TestPythonDatabaseSettlementStopClassifications(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		in             *portablepython.DatabaseSettlement
		report         *pythonruntime.SettlementReport
		wantNil        bool
		wantCode       string
		wantFlag       string
		wantNotFlag    string
		wantDBCommits  int64
		wantPubFiles   int64
		wantOverlayPen bool
	}{
		{name: "nil", in: nil, wantNil: true},
		{name: "published", in: &portablepython.DatabaseSettlement{Outcome: portablepython.DatabasePublished}, wantNil: true},
		{name: "overlay_pending", in: &portablepython.DatabaseSettlement{Outcome: portablepython.DatabaseOverlayPending}, wantNil: true},
		{
			name:     "conflict",
			in:       &portablepython.DatabaseSettlement{Outcome: portablepython.DatabaseRefused, Reason: "stale_generation", Objects: []string{"notes"}},
			wantCode: "COMMAND_DATABASE_STOPPED",
			wantFlag: "database_conflict",
		},
		{
			name: "partial_settlement_db_committed_late_file_conflict",
			in: (portablepython.SettlementDecision{
				ExecutionID:      "exec-1",
				Kind:             portablepython.CommitKindMixed,
				Decision:         portablepython.DatabasePartialSettlement,
				OverlayPending:   true,
				RestoreAvailable: true,
				CommittedSteps:   []string{"root:main"},
				RootOutcomes:     []portablepython.DatabaseRootOutcome{{Root: "root.db", Outcome: portablepython.DatabasePublished, Generation: 2}},
			}).ToDatabaseSettlement(),
			wantCode:       "COMMAND_DATABASE_STOPPED",
			wantFlag:       "database_partial_settlement",
			wantDBCommits:  1,
			wantOverlayPen: true,
		},
		{
			name: "partial_settlement_file_steps_do_not_imply_db_commit",
			in: (portablepython.SettlementDecision{
				ExecutionID:    "exec-2",
				Kind:           portablepython.CommitKindFileOnly,
				Decision:       portablepython.DatabasePartialSettlement,
				CommittedSteps: []string{"file:a.txt"},
			}).ToDatabaseSettlement(),
			report: &pythonruntime.SettlementReport{
				Published: []pythonruntime.PublishedChange{{Target: pythonruntime.CanonicalTarget{RelPath: "a.txt"}}},
			},
			wantCode:      "COMMAND_DATABASE_STOPPED",
			wantFlag:      "database_partial_settlement",
			wantDBCommits: 0,
			wantPubFiles:  1,
		},
		{
			name:     "discarded",
			in:       &portablepython.DatabaseSettlement{Outcome: portablepython.DatabaseDiscarded, DiscardedStatements: 3},
			wantCode: "COMMAND_DATABASE_STOPPED",
			wantFlag: "database_discarded",
		},
		{
			name:        "protected_copy_refused_distinct_from_invalid_plan",
			in:          &portablepython.DatabaseSettlement{Outcome: portablepython.DatabaseRefused, Reason: "protected_copy_refused"},
			wantCode:    "COMMAND_DATABASE_STOPPED",
			wantFlag:    "database_protected_copy_refused",
			wantNotFlag: "database_plan_invalid",
		},
		{
			name:        "invalid_plan_distinct_from_protected_copy",
			in:          &portablepython.DatabaseSettlement{Outcome: portablepython.DatabaseRefused, Reason: "invalid_plan"},
			wantCode:    "COMMAND_DATABASE_STOPPED",
			wantFlag:    "database_plan_invalid",
			wantNotFlag: "database_protected_copy_refused",
		},
		{
			name: "unsupported_shape_from_root",
			in: &portablepython.DatabaseSettlement{
				Outcome: portablepython.DatabaseRefused,
				RootOutcomes: []portablepython.DatabaseRootOutcome{
					{Root: "root.db", Outcome: portablepython.DatabaseRefused, Code: shell.CodeShapeUnsupported, Reason: string(shell.ShapeNullableKey), Objects: []string{"notes"}},
				},
			},
			wantCode: shell.CodeShapeUnsupported,
		},
		{
			name: "unsupported_shape_after_published_root_preserves_confirmed_effects",
			in: (portablepython.SettlementDecision{
				ExecutionID:      "exec-shape-after-commit",
				Kind:             portablepython.CommitKindRootOnly,
				Decision:         portablepython.DatabasePartialSettlement,
				RestoreAvailable: true,
				CommittedSteps:   []string{"db_commit:a.db"},
				RootOutcomes: []portablepython.DatabaseRootOutcome{
					{Root: "a.db", Outcome: portablepython.DatabasePublished, Generation: 2},
					{Root: "b.db", Outcome: portablepython.DatabaseRefused, Code: shell.CodeShapeUnsupported, Reason: string(shell.ShapeNullableKey), Objects: []string{"notes"}},
				},
			}).ToDatabaseSettlement(),
			wantCode:      "COMMAND_DATABASE_STOPPED",
			wantFlag:      "database_partial_settlement",
			wantDBCommits: 1,
		},
		{
			name: "unsupported_shape_with_interrupted_preserves_uncertainty",
			in: (portablepython.SettlementDecision{
				ExecutionID:    "exec-shape-interrupted",
				Kind:           portablepython.CommitKindRootOnly,
				Decision:       portablepython.DatabaseInterrupted,
				CommittedSteps: []string{"db_commit:a.db"},
				RootOutcomes: []portablepython.DatabaseRootOutcome{
					{Root: "a.db", Outcome: portablepython.DatabasePublished, Generation: 2},
					{Root: "b.db", Outcome: portablepython.DatabaseRefused, Code: shell.CodeShapeUnsupported, Reason: string(shell.ShapeNullableKey)},
				},
			}).ToDatabaseSettlement(),
			wantCode:      "COMMAND_DATABASE_STOPPED",
			wantFlag:      "database_uncertain",
			wantDBCommits: 1,
		},
		{
			name: "interrupted_preserves_confirmed_db_root",
			in: (portablepython.SettlementDecision{
				ExecutionID:    "exec-3",
				Kind:           portablepython.CommitKindRootOnly,
				Decision:       portablepython.DatabaseInterrupted,
				CommittedSteps: []string{"root:main"},
				RootOutcomes:   []portablepython.DatabaseRootOutcome{{Root: "root.db", Outcome: portablepython.DatabasePublished, Generation: 3}},
			}).ToDatabaseSettlement(),
			wantCode:      "COMMAND_DATABASE_STOPPED",
			wantFlag:      "database_uncertain",
			wantDBCommits: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := PythonDatabaseSettlementStop(tc.in, tc.report)
			if tc.wantNil {
				if got != nil {
					t.Fatalf("got %+v, want nil", got)
				}
				return
			}
			if got == nil || got.Code != tc.wantCode || !got.NoFallback {
				t.Fatalf("got %+v, want code %s NoFallback=true", got, tc.wantCode)
			}
			if tc.wantFlag != "" && got.Data[tc.wantFlag] != true {
				t.Fatalf("flag %s not set in %+v", tc.wantFlag, got.Data)
			}
			if tc.wantNotFlag != "" && got.Data[tc.wantNotFlag] == true {
				t.Fatalf("flag %s must not be set in %+v", tc.wantNotFlag, got.Data)
			}
			if got.Data["database_commits"] != tc.wantDBCommits {
				t.Fatalf("database_commits = %v, want %d", got.Data["database_commits"], tc.wantDBCommits)
			}
			if got.Data["database_published_files"] != tc.wantPubFiles {
				t.Fatalf("database_published_files = %v, want %d", got.Data["database_published_files"], tc.wantPubFiles)
			}
			if (got.Data["database_overlay_pending"] == true) != tc.wantOverlayPen {
				t.Fatalf("database_overlay_pending = %v, want %t", got.Data["database_overlay_pending"], tc.wantOverlayPen)
			}
		})
	}
}

func TestPythonTerminalRejectionPreservesConfirmedDatabaseEffects(t *testing.T) {
	t.Parallel()
	resp := &portablepython.ToolResponse{
		Stop: &pythonruntime.TerminalStop{
			Code:   pythonruntime.StopRevisionConflict,
			Reason: "file changed concurrently",
		},
		Settlement: &pythonruntime.SettlementReport{
			Published: []pythonruntime.PublishedChange{{Target: pythonruntime.CanonicalTarget{RelPath: "a.txt"}}},
			Conflicts: []pythonruntime.RevisionConflict{{Target: pythonruntime.CanonicalTarget{RelPath: "b.txt"}, ExpectedRevision: "r1", ActualRevision: "r2"}},
		},
		Databases: &portablepython.DatabaseSettlement{
			Outcome:          portablepython.DatabasePartialSettlement,
			RestoreAvailable: true,
			OverlayPending:   true,
			RootOutcomes:     []portablepython.DatabaseRootOutcome{{Root: "root.db", Outcome: portablepython.DatabasePublished, Generation: 2}},
		},
	}
	got := pythonTerminalRejectionForTurn(resp, tools.ToolContext{})
	if got == nil || got.Code != string(pythonruntime.StopRevisionConflict) {
		t.Fatalf("got %+v, want %s", got, pythonruntime.StopRevisionConflict)
	}
	if got.Data["database_commits"] != int64(1) || got.Data["database_published_files"] != int64(1) || got.Data["prior_completed_effects"] != 2 || got.Data["database_restore_available"] != true || got.Data["database_overlay_pending"] != true {
		t.Fatalf("confirmed database/file effects not preserved: %+v", got.Data)
	}
}

func TestDatabaseStopHandlesConflictAndUnsupportedShape(t *testing.T) {
	t.Parallel()
	shape := DatabaseStop(shell.Unsupported, &shell.UnsupportedShapeError{
		Code:   shell.CodeShapeUnsupported,
		Reason: shell.ShapeCrossTableTrigger,
		Object: "events",
	}, shell.Result{})
	if shape.Code != shell.CodeShapeUnsupported || shape.Data["database_shape_reason"] != string(shell.ShapeCrossTableTrigger) || !slices.Equal(shape.Data["database_objects"].([]string), []string{"events"}) {
		t.Fatalf("unexpected shape stop: %+v", shape)
	}
	conflict := DatabaseStop(shell.Stale, &shell.ConflictError{
		Reason:  "changeset_conflict",
		Objects: []string{"notes"},
	}, shell.Result{})
	if conflict.Code != "COMMAND_DATABASE_STOPPED" || conflict.Data["database_conflict"] != true || conflict.Data["database_kind"] != "changeset_conflict" || !slices.Equal(conflict.Data["database_objects"].([]string), []string{"notes"}) {
		t.Fatalf("unexpected conflict stop: %+v", conflict)
	}
}

type settlementNoSource struct{}

func (settlementNoSource) Load(context.Context, []string) (relation.Snapshot, error) {
	return relation.Snapshot{ID: "epoch", Tables: map[string][][]any{"snapshot": {{int64(1), "epoch", "visible"}}}}, nil
}
func (settlementNoSource) Close() error { return nil }

type settlementFixtureBudget struct{ held atomic.Int64 }

func (b *settlementFixtureBudget) Reserve(_ context.Context, _ string, n int64) (func(), error) {
	if n < 0 {
		return nil, errors.New("negative reservation")
	}
	b.held.Add(n)
	return func() { b.held.Add(-n) }, nil
}

type settlementEnv struct {
	svc      *portablepython.Service
	block    *toolfeedback.BlockPlane
	observed *[]oar.ResolvedSteps
	frame    *workspace.Frame
	broker   shell.Broker
	budget   *settlementFixtureBudget
	order    []string
	roots    map[string]string
	writable map[string]bool
	keys     []string
	receipts *portablepython.SettlementReceiptStore
	memStore *pythondocuments.MemoryDocumentStore
}

func newSettlementStopEnv(t *testing.T) *settlementEnv {
	t.Helper()
	ctx := t.Context()
	imageDir, err := portablepython.DiscoverImageDir()
	if err != nil {
		if os.Getenv("PW_REQUIRE_NATIVE_QUAL") == "1" {
			t.Fatalf("required portable Python image unavailable: %v", err)
		}
		t.Skip("staged portable Python image unavailable")
	}
	svc, err := portablepython.NewService(ctx, portablepython.ServiceConfig{ImageDir: imageDir, ScratchRoot: t.TempDir()})
	testutil.FailErr(t, "open portable Python service", err)
	t.Cleanup(func() { testutil.FailErr(t, "close portable Python service", svc.Close(context.Background())) })

	testutil.FailErr(t, "anchors", anchorcatalog.InstallBundled())
	loader, err := oar.NewLoader(filepath.Join(configlayout.FindModuleRoot(), "..", "schemas"))
	testutil.FailErr(t, "load oar schema", err)
	rules, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "load policy", err)
	pipeline := oar.NewGuardPipeline(rules, loader, oar.NewCounterStore())
	pipeline.EnableAnchor(oar.AnchorToolRejected)
	cfg, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load hints", err)
	bp := &toolfeedback.BlockPlane{Pipeline: pipeline, Renderer: oar.NewRenderer(guidance.NewStaticRejectFormatter(cfg), nil)}

	var observed []oar.ResolvedSteps
	oar.ActiveNextStepObservers.Store(t.Name(), oar.NextStepObserver(func(r *oar.Rule, steps oar.ResolvedSteps) {
		if r.ID == "COMMAND_DATABASE_STOPPED" || r.ID == shell.CodeShapeUnsupported {
			observed = append(observed, steps)
		}
	}))
	t.Cleanup(func() { oar.ActiveNextStepObservers.Delete(t.Name()) })

	private, virtual := t.TempDir(), t.TempDir()
	reg := &databaseRegistry{workspace.Inventory{
		Scope: workspace.Scope{Project: "p", Session: "s", Actor: "coordinator"},
		Roots: []workspace.Root{
			{ID: "root-a", Label: "alpha", Variable: "alpha", Authority: "v1", Visible: true},
			{ID: "root-b", Label: "beta", Variable: "beta", Authority: "v1", Visible: true},
		},
	}}
	dir := workspace.NewDirectory(private, nil)
	t.Cleanup(func() { testutil.FailErr(t, "close workspace dir", dir.Close()) })
	frame, err := dir.Capture(ctx, reg, reg.Scope)
	testutil.FailErr(t, "capture frame", err)
	broker, err := frame.StoredBroker(virtual, true, func(context.Context, string, string) (relation.Source, io.Closer, error) {
		return settlementNoSource{}, settlementNoSource{}, nil
	})
	testutil.FailErr(t, "stored broker", err)
	budget := new(settlementFixtureBudget)

	entries := frame.Entries()
	order := make([]string, 0, len(entries))
	rootsMap := make(map[string]string, len(entries))
	writableMap := make(map[string]bool, len(entries))
	keys := make([]string, 0, len(entries))
	for i, e := range entries {
		operand := filepath.Join(virtual, e.Name)
		res, runErr := shell.Run(ctx, shell.Invocation{
			Args:        []string{operand, "CREATE TABLE t(id INTEGER PRIMARY KEY, val TEXT); INSERT INTO t VALUES(1,'seed')"},
			Broker:      broker,
			Budget:      budget,
			Stdout:      io.Discard,
			OperationID: fmt.Sprintf("seed-%d", i),
			AdmitWrite:  func(context.Context, shell.Write) error { return nil },
		})
		if runErr != nil || res.Status != 0 {
			t.Fatalf("seed %s failed: res=%+v err=%v", e.Name, res, runErr)
		}
		order = append(order, e.Name)
		rootsMap[e.Name] = operand
		writableMap[e.Name] = true
		keys = append(keys, e.Key)
	}
	receipts, err := portablepython.NewSettlementReceiptStore(t.TempDir())
	testutil.FailErr(t, "receipt store", err)
	memStore := pythondocuments.NewMemoryDocumentStore()
	return &settlementEnv{
		svc: svc, block: bp, observed: &observed, frame: frame, broker: broker, budget: budget,
		order: order, roots: rootsMap, writable: writableMap, keys: keys, receipts: receipts, memStore: memStore,
	}
}

func (e *settlementEnv) countRows(t *testing.T, rootName string) string {
	t.Helper()
	var out strings.Builder
	res, err := shell.Run(t.Context(), shell.Invocation{
		Args:   []string{"-readonly", e.roots[rootName], "SELECT count(*) FROM t"},
		Broker: e.broker,
		Budget: e.budget,
		Stdout: &out,
	})
	if err != nil || res.Status != 0 {
		t.Fatalf("query %s failed: res=%+v err=%v", rootName, res, err)
	}
	return strings.TrimSpace(out.String())
}

// TestPythonDatabaseSettlementStopFromProductionSettlement proves through real
// settlement_publish.go execution what outcomes reach PythonDatabaseSettlementStop
// and verifies the delivered OAR recovery action forbids replay of committed work.
func TestPythonDatabaseSettlementStopFromProductionSettlement(t *testing.T) {
	t.Run("preflight_excludes_shape_unsupported_after_first_root", func(t *testing.T) {
		env := newSettlementStopEnv(t)
		first, second := env.order[0], env.order[1]
		code := fmt.Sprintf(`
import os, sqlite3
db1 = sqlite3.connect(os.environ['db'] + '/%s')
db1.execute("INSERT INTO t VALUES(2, 'from-first')")
db1.commit()
db1.close()
db2 = sqlite3.connect(os.environ['db'] + '/%s')
db2.execute("CREATE TABLE bad(k TEXT PRIMARY KEY)")
db2.execute("INSERT INTO bad VALUES(NULL)")
db2.commit()
db2.close()
`, first, second)
		resp, err := env.svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
			ExecutionID: "prod-preflight-shape",
			RawArgs:     map[string]any{"code": code},
			CallID:      "prod-preflight-shape",
			Actor:       "coordinator",
			View:        "primary",
			Surface:     "agent",
			Store:       env.memStore,
			RootSpecs:   []pythondocuments.RootSpec{{ID: "default", Label: "workspace", Default: true}},
			Settlement:  portablepython.SettlementOptions{Store: env.receipts},
			Databases: func(context.Context, string) (portablepython.Databases, error) {
				return portablepython.Databases{
					Namespace:       env.frame.Namespace(),
					Order:           env.order,
					Roots:           env.roots,
					Writable:        env.writable,
					Broker:          env.broker,
					Budget:          env.budget,
					Validate:        func(ctx context.Context) error { return env.frame.Guard(ctx, env.keys, func() error { return nil }) },
					SettlementStore: env.receipts,
					AdmitWrite:      func(context.Context, string, shell.Write) error { return nil },
				}, nil
			},
		})
		testutil.FailErr(t, "execute", err)
		if resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabaseRefused {
			t.Fatalf("expected preflight DatabaseRefused, got %+v", resp.Databases)
		}
		if got := env.countRows(t, first); got != "1" {
			t.Fatalf("first root committed despite second root unsupported shape: rows=%s", got)
		}
		stop := PythonDatabaseSettlementStop(resp.Databases, resp.Settlement)
		if stop == nil || stop.Code != shell.CodeShapeUnsupported {
			t.Fatalf("got %+v, want %s", stop, shell.CodeShapeUnsupported)
		}
		if stop.Data["database_commits"] != int64(0) || stop.Data["database_published_files"] != int64(0) || stop.Data["program_completed_effects"] != int64(0) || stop.Data["program_uncertain_effects"] != int64(0) || stop.Data["program_effects_final"] != true || stop.Data["database_shape_reason"] != string(shell.ShapeNullableKey) {
			t.Fatalf("unexpected shape stop facts: %+v", stop.Data)
		}
		*env.observed = nil
		oarErr := env.block.RejectObservation(t.Context(), "python", toolcontract.CoordinatorProfileID, map[string]any{"code": code}, stop)
		if oarErr == nil || !strings.Contains(oarErr.Error(), "Nothing was published to the session database.") || !strings.Contains(oarErr.Error(), string(shell.ShapeNullableKey)) {
			t.Fatalf("unexpected OAR delivery: %v", oarErr)
		}
	})

	t.Run("later_root_commit_failure_after_first_commit", func(t *testing.T) {
		env := newSettlementStopEnv(t)
		first, second := env.order[0], env.order[1]
		code := fmt.Sprintf(`
import os, sqlite3
for name in (%q, %q):
    db = sqlite3.connect(os.environ['db'] + '/' + name)
    db.execute("INSERT INTO t VALUES(2, 'staged')")
    db.commit()
    db.close()
`, first, second)
		resp, err := env.svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
			ExecutionID: "prod-later-root-fail",
			RawArgs:     map[string]any{"code": code},
			CallID:      "prod-later-root-fail",
			Actor:       "coordinator",
			View:        "primary",
			Surface:     "agent",
			Store:       env.memStore,
			RootSpecs:   []pythondocuments.RootSpec{{ID: "default", Label: "workspace", Default: true}},
			Settlement:  portablepython.SettlementOptions{Store: env.receipts},
			Databases: func(context.Context, string) (portablepython.Databases, error) {
				return portablepython.Databases{
					Namespace:       env.frame.Namespace(),
					Order:           env.order,
					Roots:           env.roots,
					Writable:        env.writable,
					Broker:          env.broker,
					Budget:          env.budget,
					Validate:        func(ctx context.Context) error { return env.frame.Guard(ctx, env.keys, func() error { return nil }) },
					SettlementStore: env.receipts,
					AdmitWrite:      func(context.Context, string, shell.Write) error { return nil },
					StepHook: func(ctx context.Context, step string) error {
						if step == "after_db_save:"+first {
							r, rErr := shell.Run(ctx, shell.Invocation{
								Args:        []string{env.roots[second], "INSERT INTO t VALUES(99,'concurrent')"},
								Broker:      env.broker,
								Budget:      env.budget,
								Stdout:      io.Discard,
								OperationID: "concurrent-second-root",
								AdmitWrite:  func(context.Context, shell.Write) error { return nil },
							})
							if rErr != nil || r.Status != 0 {
								return fmt.Errorf("concurrent write failed: %+v %w", r, rErr)
							}
						}
						return nil
					},
				}, nil
			},
		})
		testutil.FailErr(t, "execute", err)
		if resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabasePartialSettlement {
			t.Fatalf("expected DatabasePartialSettlement, got %+v", resp.Databases)
		}
		stop := PythonDatabaseSettlementStop(resp.Databases, resp.Settlement)
		if stop == nil || stop.Code != "COMMAND_DATABASE_STOPPED" {
			t.Fatalf("got %+v, want COMMAND_DATABASE_STOPPED", stop)
		}
		if stop.Data["database_partial_settlement"] != true || stop.Data["database_commits"] != int64(1) || stop.Data["database_published_files"] != int64(0) || stop.Data["program_completed_effects"] != int64(1) || stop.Data["database_restore_available"] != true {
			t.Fatalf("confirmed first-root commit facts lost: %+v", stop.Data)
		}
		*env.observed = nil
		oarErr := env.block.RejectObservation(t.Context(), "python", toolcontract.CoordinatorProfileID, map[string]any{"code": code}, stop)
		if oarErr == nil || !strings.Contains(oarErr.Error(), "Confirmed database commits in this invocation: 1.") || !strings.Contains(oarErr.Error(), "Do not retry already-committed effects") {
			t.Fatalf("unexpected OAR recovery action: %v", oarErr)
		}
		for _, steps := range *env.observed {
			if len(steps.Calls) != 0 {
				t.Fatalf("partial settlement must not offer replay calls: %+v", steps.Calls)
			}
		}
	})

	t.Run("file_conflict_after_database_commit", func(t *testing.T) {
		env := newSettlementStopEnv(t)
		first := env.order[0]
		target := pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "default", RelPath: "doc.txt"}
		_, err := env.memStore.PublishWrite(t.Context(), pythondocuments.PublishWriteRequest{
			Target: target, BaseRevision: pythondocuments.DocumentRevision{RootID: "default", Absent: true}, Bytes: []byte("v1"), Mode: 0o600, Create: true,
		})
		testutil.FailErr(t, "seed doc", err)
		code := fmt.Sprintf(`
import os, sqlite3
db = sqlite3.connect(os.environ['db'] + '/%s')
db.execute("INSERT INTO t VALUES(2, 'staged')")
db.commit()
db.close()
with open("/workspace/doc.txt", "r") as f:
    _ = f.read()
with open("/workspace/doc.txt", "w") as f:
    f.write("python-v2")
`, first)
		resp, err := env.svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
			ExecutionID: "prod-file-conflict",
			RawArgs:     map[string]any{"code": code},
			CallID:      "prod-file-conflict",
			Actor:       "coordinator",
			View:        "primary",
			Surface:     "agent",
			Store:       env.memStore,
			RootSpecs:   []pythondocuments.RootSpec{{ID: "default", Label: "workspace", Default: true}},
			Settlement:  portablepython.SettlementOptions{Store: env.receipts},
			Databases: func(context.Context, string) (portablepython.Databases, error) {
				return portablepython.Databases{
					Namespace:       env.frame.Namespace(),
					Order:           env.order,
					Roots:           env.roots,
					Writable:        env.writable,
					Broker:          env.broker,
					Budget:          env.budget,
					Validate:        func(ctx context.Context) error { return env.frame.Guard(ctx, env.keys, func() error { return nil }) },
					SettlementStore: env.receipts,
					AdmitWrite:      func(context.Context, string, shell.Write) error { return nil },
					StepHook: func(ctx context.Context, step string) error {
						if step == "overlay_publish" {
							snap, _ := env.memStore.StatDocument(ctx, target)
							_, pErr := env.memStore.PublishWrite(ctx, pythondocuments.PublishWriteRequest{
								Target: target, BaseRevision: snap.Revision, Bytes: []byte("external-v2"), Mode: 0o600,
							})
							return pErr
						}
						return nil
					},
				}, nil
			},
		})
		testutil.FailErr(t, "execute", err)
		if resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabasePartialSettlement {
			t.Fatalf("expected DatabasePartialSettlement, got %+v", resp.Databases)
		}
		stop := PythonDatabaseSettlementStop(resp.Databases, resp.Settlement)
		if stop == nil || stop.Code != "COMMAND_DATABASE_STOPPED" {
			t.Fatalf("got %+v, want COMMAND_DATABASE_STOPPED", stop)
		}
		if stop.Data["database_partial_settlement"] != true || stop.Data["database_commits"] != int64(1) || stop.Data["database_kind"] != "file_conflict" || stop.Data["database_restore_available"] != true || stop.Data["database_overlay_pending"] == true {
			t.Fatalf("confirmed commit/file-conflict facts unexpected: %+v", stop.Data)
		}
		*env.observed = nil
		oarErr := env.block.RejectObservation(t.Context(), "python", toolcontract.CoordinatorProfileID, map[string]any{"code": code}, stop)
		if oarErr == nil || !strings.Contains(oarErr.Error(), "Confirmed database commits in this invocation: 1.") || !strings.Contains(oarErr.Error(), "Host-only restore is available for the committed database receipt.") || !strings.Contains(oarErr.Error(), "Do not retry already-committed effects") {
			t.Fatalf("unexpected OAR recovery action: %v", oarErr)
		}
		for _, steps := range *env.observed {
			if len(steps.Calls) != 0 {
				t.Fatalf("file conflict partial settlement must not offer replay calls: %+v", steps.Calls)
			}
		}
	})

	t.Run("interruption_after_database_commit", func(t *testing.T) {
		env := newSettlementStopEnv(t)
		first := env.order[0]
		code := fmt.Sprintf(`
import os, sqlite3
db = sqlite3.connect(os.environ['db'] + '/%s')
db.execute("INSERT INTO t VALUES(2, 'staged')")
db.commit()
db.close()
`, first)
		resp, err := env.svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
			ExecutionID: "prod-interrupted",
			RawArgs:     map[string]any{"code": code},
			CallID:      "prod-interrupted",
			Actor:       "coordinator",
			View:        "primary",
			Surface:     "agent",
			Store:       env.memStore,
			RootSpecs:   []pythondocuments.RootSpec{{ID: "default", Label: "workspace", Default: true}},
			Settlement:  portablepython.SettlementOptions{Store: env.receipts},
			Databases: func(context.Context, string) (portablepython.Databases, error) {
				return portablepython.Databases{
					Namespace:       env.frame.Namespace(),
					Order:           env.order,
					Roots:           env.roots,
					Writable:        env.writable,
					Broker:          env.broker,
					Budget:          env.budget,
					Validate:        func(ctx context.Context) error { return env.frame.Guard(ctx, env.keys, func() error { return nil }) },
					SettlementStore: env.receipts,
					AdmitWrite:      func(context.Context, string, shell.Write) error { return nil },
					StepHook: func(_ context.Context, step string) error {
						if step == "after_db_commit:"+first {
							return errors.New("simulated crash after commit")
						}
						return nil
					},
				}, nil
			},
		})
		testutil.FailErr(t, "execute", err)
		if resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabaseInterrupted {
			t.Fatalf("expected DatabaseInterrupted, got %+v", resp.Databases)
		}
		stop := PythonDatabaseSettlementStop(resp.Databases, resp.Settlement)
		if stop == nil || stop.Code != "COMMAND_DATABASE_STOPPED" {
			t.Fatalf("got %+v, want COMMAND_DATABASE_STOPPED", stop)
		}
		if stop.Data["database_uncertain"] != true || stop.Data["database_commits"] != int64(1) || stop.Data["program_effects_final"] != false || stop.Data["program_completed_effects"] != int64(1) || stop.Data["program_uncertain_effects"] != int64(1) || stop.Data["database_restore_available"] != true {
			t.Fatalf("confirmed/uncertain facts lost on interruption: %+v", stop.Data)
		}
		*env.observed = nil
		oarErr := env.block.RejectObservation(t.Context(), "python", toolcontract.CoordinatorProfileID, map[string]any{"code": code}, stop)
		if oarErr == nil || !strings.Contains(oarErr.Error(), "Confirmed database commits in this invocation: 1.") || !strings.Contains(oarErr.Error(), "Publication is uncertain.") || !strings.Contains(oarErr.Error(), "Do not replay this operation.") {
			t.Fatalf("unexpected OAR recovery action: %v", oarErr)
		}
		for _, steps := range *env.observed {
			if len(steps.Calls) != 0 {
				t.Fatalf("interrupted settlement must not offer replay calls: %+v", steps.Calls)
			}
		}
	})
}
