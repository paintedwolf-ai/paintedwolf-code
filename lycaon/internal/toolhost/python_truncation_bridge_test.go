package toolhost

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

func TestCommandPythonResponseCarriesTruncationReceiptAndEffects(t *testing.T) {
	resp := &portablepython.ToolResponse{
		ExecutionID:          "exec-trunc-1",
		ReceiptID:            "rcpt-trunc-1",
		Backend:              pythonruntime.BackendNativeAOT,
		EngineTag:            "test-engine",
		ExitCode:             0,
		CleanCompletion:      true,
		Stdout:               "preview-out",
		Stderr:               "preview-err",
		StdoutTruncated:      true,
		StderrTruncated:      true,
		StageStdoutDelivered: true,
		StageStderrDelivered: true,
		Settlement: &pythonruntime.SettlementReport{
			Published: []pythonruntime.PublishedChange{{Target: pythonruntime.CanonicalTarget{RelPath: "a.txt"}}},
		},
		Stop: &pythonruntime.TerminalStop{
			Code:   pythonruntime.StopWorkLimitExceeded,
			Reason: "fuel exhausted",
		},
		Usage: pythonruntime.ResourceUsage{GuestWork: 42},
	}

	got := commandPythonResponseFromTool(command.PythonExecutionRequest{}, resp)
	if !got.StdoutTruncated || !got.StderrTruncated {
		t.Fatalf("expected both truncation flags carried through bridge, got %+v", got)
	}
	if !got.StageStdoutDelivered || !got.StageStderrDelivered {
		t.Fatalf("expected stage delivery flags carried through bridge, got %+v", got)
	}
	if got.ExecutionID != "exec-trunc-1" || got.ReceiptID != "rcpt-trunc-1" {
		t.Fatalf("expected execution/receipt identity carried through bridge, got %+v", got)
	}
	if got.Backend != string(pythonruntime.BackendNativeAOT) || got.EngineTag != "test-engine" {
		t.Fatalf("expected runtime identity carried through bridge, got %+v", got)
	}
	if got.EffectCertainty != toolcontract.EffectCompleted {
		t.Fatalf("expected EffectCertainty=%q when publications landed, got %q", toolcontract.EffectCompleted, got.EffectCertainty)
	}
	if got.StopReject.BeforeEffect {
		t.Fatalf("expected BeforeEffect=false after publication, got true")
	}
	if got.StopReject.MachineErrorCode() != string(pythonruntime.StopWorkLimitExceeded) || got.StopReject.Data["reason"] != "fuel exhausted" {
		t.Fatalf("expected guest stop preserved, got %+v", got)
	}
}

func TestCommandPythonResponseEffectCertaintyAndBeforeEffect(t *testing.T) {
	t.Run("partial or errored HTTP response preserves EffectUnknown", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			rec  pythonadmission.HTTPRecord
		}{
			{name: "partial failure after response start", rec: pythonadmission.HTTPRecord{Method: "POST", URL: "https://example.test/mutate", Status: 200, PartialFailure: true}},
			{name: "connection reset after request sent", rec: pythonadmission.HTTPRecord{Method: "POST", URL: "https://example.test/mutate", Error: "unexpected EOF"}},
			{name: "zero status attempted request", rec: pythonadmission.HTTPRecord{Method: "POST", URL: "https://example.test/mutate", Status: 0}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				adm := pythonadmission.NewMemoryEvidenceStore()
				adm.RecordHTTP(tc.rec)
				resp := &portablepython.ToolResponse{
					ExecutionID:       "exec-http-uncertain",
					ReceiptID:         "rcpt-http-uncertain",
					ExitCode:          1,
					AdmissionEvidence: adm,
					Stop: &pythonruntime.TerminalStop{
						Code:   pythonruntime.StopEffectNotAllowed,
						Reason: "upstream failed mid-response",
					},
					Usage: pythonruntime.ResourceUsage{GuestWork: 100},
				}
				got := commandPythonResponseFromTool(command.PythonExecutionRequest{}, resp)
				if got.EffectCertainty != toolcontract.EffectUnknown {
					t.Fatalf("expected EffectUnknown for %s, got %q", tc.name, got.EffectCertainty)
				}
				if got.StopReject.BeforeEffect {
					t.Fatalf("expected BeforeEffect=false for %s", tc.name)
				}
			})
		}
	})

	t.Run("genuine pre-launch refusal sets NoEffect and BeforeEffect", func(t *testing.T) {
		resp := &portablepython.ToolResponse{
			ExecutionID: "exec-prelaunch",
			ExitCode:    1,
			Stop: &pythonruntime.TerminalStop{
				Code:   "COMMAND_OPERAND_INVALID",
				Reason: "missing console entry",
			},
			Usage: pythonruntime.ResourceUsage{GuestWork: 0},
		}
		got := commandPythonResponseFromTool(command.PythonExecutionRequest{}, resp)
		if got.EffectCertainty != toolcontract.NoEffect {
			t.Fatalf("expected NoEffect for pre-launch refusal, got %q", got.EffectCertainty)
		}
		if !got.StopReject.BeforeEffect {
			t.Fatal("expected BeforeEffect=true for pre-launch refusal")
		}
	})

	t.Run("partial settlement failure preserves EffectUnknown", func(t *testing.T) {
		resp := &portablepython.ToolResponse{
			ExecutionID: "exec-partial-pub",
			ReceiptID:   "rcpt-partial-pub",
			Settlement: &pythonruntime.SettlementReport{
				Published:      []pythonruntime.PublishedChange{{Target: pythonruntime.CanonicalTarget{RelPath: "a.txt"}}},
				PartialFailure: errors.New("second file conflicted"),
			},
			Usage: pythonruntime.ResourceUsage{GuestWork: 50},
		}
		got := commandPythonResponseFromTool(command.PythonExecutionRequest{}, resp)
		if got.EffectCertainty != toolcontract.EffectUnknown {
			t.Fatalf("expected EffectUnknown for partial publication failure, got %q", got.EffectCertainty)
		}
		if got.StopReject.BeforeEffect {
			t.Fatal("expected BeforeEffect=false for partial publication failure")
		}
	})
}

func TestRecordCommandPythonRuntimeFactPreservesInitiatingToolAndConcurrentStages(t *testing.T) {
	out := &tools.ToolInvocationOut{}
	const stages = 8
	var wg sync.WaitGroup
	for i := range stages {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			toolName := "command"
			if i%2 == 1 {
				toolName = "verify"
			}
			cmdReq := command.PythonExecutionRequest{
				InitiatingTool:   toolName,
				CommandName:      "python3",
				ProgramID:        "prog-concurrent",
				StageExecutionID: fmt.Sprintf("stage-%d", i),
			}
			resp := &portablepython.ToolResponse{
				ExecutionID:      fmt.Sprintf("exec-%d", i),
				ReceiptID:        fmt.Sprintf("rcpt-%d", i),
				Backend:          pythonruntime.BackendNativeAOT,
				ExitCode:         0,
				CleanCompletion:  true,
				UnresolvedPlaces: []pythonruntime.ReferencePlace{{Kind: "file", Path: fmt.Sprintf("f-%d.txt", i), Count: 1}},
			}
			recordCommandPythonPlaces(out, resp)
			recordCommandPythonRuntimeFact(out, cmdReq, resp, "")
		}(i)
	}
	wg.Wait()

	if len(out.Facts.PythonStageRuntimes) != stages {
		t.Fatalf("recorded %d runtime facts, want %d", len(out.Facts.PythonStageRuntimes), stages)
	}
	if len(out.Facts.PythonUnresolvedPlaces) != stages {
		t.Fatalf("recorded %d unresolved place observations, want %d", len(out.Facts.PythonUnresolvedPlaces), stages)
	}
	seenReceipts := map[string]bool{}
	sawVerify := false
	sawCommand := false
	for _, fact := range out.Facts.PythonStageRuntimes {
		seenReceipts[fact.ReceiptID] = true
		if fact.InitiatingTool == "verify" {
			sawVerify = true
		}
		if fact.InitiatingTool == "command" {
			sawCommand = true
		}
	}
	if len(seenReceipts) != stages {
		t.Fatalf("expected %d distinct per-stage receipts, got %d", stages, len(seenReceipts))
	}
	if !sawVerify || !sawCommand {
		t.Fatalf("expected both verify and command initiating tools preserved, sawVerify=%v sawCommand=%v", sawVerify, sawCommand)
	}
	if out.PythonReceiptID != "" {
		t.Fatalf("stage fact recording must not mutate outer-envelope PythonReceiptID, got %q", out.PythonReceiptID)
	}
}

func TestCommandPythonSettlementBridgeDistinguishesSuccessFailureAndConflict(t *testing.T) {
	t.Parallel()

	t.Run("clean create and manifest-only succeed without stop", func(t *testing.T) {
		t.Parallel()
		manifestResp := commandPythonResponseFromTool(command.PythonExecutionRequest{}, &portablepython.ToolResponse{
			ExecutionID:     "exec-manifest",
			ExitCode:        0,
			CleanCompletion: true,
			Stdout:          "[]\n",
		})
		if manifestResp.StopReject.MachineErrorCode() != "" || manifestResp.ExitCode != 0 {
			t.Fatalf("manifest-only response unexpectedly stopped: %+v", manifestResp)
		}

		writeResp := commandPythonResponseFromTool(command.PythonExecutionRequest{}, &portablepython.ToolResponse{
			ExecutionID:     "exec-create",
			ReceiptID:       "rcpt-create",
			ExitCode:        0,
			CleanCompletion: true,
			Settlement: &pythonruntime.SettlementReport{
				CleanCompletion: true,
				Published:       []pythonruntime.PublishedChange{{Target: pythonruntime.CanonicalTarget{RelPath: "report.xlsx"}}},
			},
		})
		if writeResp.StopReject.MachineErrorCode() != "" || writeResp.EffectCertainty != toolcontract.EffectCompleted {
			t.Fatalf("successful write response = %+v", writeResp)
		}
	})

	t.Run("normal non-zero guest exception remains ordinary exit", func(t *testing.T) {
		t.Parallel()
		got := commandPythonResponseFromTool(command.PythonExecutionRequest{}, &portablepython.ToolResponse{
			ExecutionID:     "exec-exc",
			ReceiptID:       "rcpt-exc",
			ExitCode:        1,
			CleanCompletion: false,
			Stderr:          "ValueError: boom\n",
		})
		if got.StopReject.MachineErrorCode() != "" || got.ExitCode != 1 {
			t.Fatalf("normal exception must stay ordinary exit 1, got %+v", got)
		}
	})

	t.Run("denied write settlement fails closed with typed stop code", func(t *testing.T) {
		t.Parallel()
		denied := commandPythonResponseFromTool(command.PythonExecutionRequest{}, &portablepython.ToolResponse{
			ExecutionID:     "exec-denied",
			ReceiptID:       "rcpt-denied",
			ExitCode:        0,
			CleanCompletion: false,
			Settlement: &pythonruntime.SettlementReport{
				CleanCompletion:     false,
				PartialFailure:      &toolrejection.ToolReject{Code: "COORDINATOR_INVESTIGATE_DENIED_PATH"},
				PartialFailureError: "write denied on investigate surface",
			},
		})
		if denied.StopReject.MachineErrorCode() != "COORDINATOR_INVESTIGATE_DENIED_PATH" || denied.StopReject.BeforeEffect || denied.EffectCertainty != toolcontract.EffectUnknown {
			t.Fatalf("denied settlement response = %+v", denied)
		}

		permDenied := commandPythonResponseFromTool(command.PythonExecutionRequest{}, &portablepython.ToolResponse{
			ExecutionID:     "exec-eperm",
			ReceiptID:       "rcpt-eperm",
			ExitCode:        0,
			CleanCompletion: false,
			Settlement: &pythonruntime.SettlementReport{
				CleanCompletion:     false,
				Published:           []pythonruntime.PublishedChange{{Target: pythonruntime.CanonicalTarget{RelPath: "a.txt"}}},
				PartialFailure:      fs.ErrPermission,
				PartialFailureError: "permission denied",
			},
		})
		if permDenied.StopReject.MachineErrorCode() != "WRITE_PATH_DENIED" || permDenied.StopReject.Data["published_count"] != 1 || permDenied.EffectCertainty != toolcontract.EffectUnknown {
			t.Fatalf("partial permission failure response = %+v", permDenied)
		}
	})

	t.Run("revision conflict maps to COMMAND_REVISION_CONFLICT", func(t *testing.T) {
		t.Parallel()
		got := commandPythonResponseFromTool(command.PythonExecutionRequest{}, &portablepython.ToolResponse{
			ExecutionID:     "exec-conflict",
			ReceiptID:       "rcpt-conflict",
			ExitCode:        0,
			CleanCompletion: false,
			Settlement: &pythonruntime.SettlementReport{
				CleanCompletion:     false,
				Conflicts:           []pythonruntime.RevisionConflict{{Target: pythonruntime.CanonicalTarget{RelPath: "a.txt"}}},
				PartialFailureError: "revision mismatch",
			},
		})
		if got.StopReject.MachineErrorCode() != "COMMAND_REVISION_CONFLICT" || got.StopReject.BeforeEffect {
			t.Fatalf("conflict response = %+v", got)
		}
	})
}

func TestBindPythonRootPolicyPublishWriteImplementInvestigate(t *testing.T) {
	t.Parallel()
	profiles, err := sandbox.LoadToolProfiles()
	if err != nil {
		t.Fatalf("LoadToolProfiles: %v", err)
	}
	scopes, err := sandbox.LoadPathScopes()
	if err != nil {
		t.Fatalf("LoadPathScopes: %v", err)
	}
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true}, profiles)
	boundary.SetPathScopes(scopes)

	wsDir := t.TempDir()
	var baseTC tools.ToolContext
	baseTC.Identity.SessionID = "sess-write"
	baseTC.Identity.Agent = toolcontract.CoordinatorProfileID
	baseTC.Source.ActiveRootID = "ws"
	baseTC.Source.Roots = []projectroot.RootRef{{ID: "ws", Label: "ws", Path: wsDir}}
	baseTC.Turn.TurnSurfaceID = toolcontract.SurfaceImplementInvestigate

	// 1. Authorized implement_investigate create & replace materialize bytes on disk.
	roots, _ := buildPythonRoots(t.Context(), boundary, baseTC, "command", false)
	store := pythondocuments.NewHostDocumentStore(roots, nil, native.NewPythonMutationDoor(baseTC, roots))
	target := pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "ws", RelPath: "standalone.txt"}
	res, err := store.PublishWrite(t.Context(), pythondocuments.PublishWriteRequest{
		Target: target, BaseRevision: pythondocuments.DocumentRevision{Absent: true}, Bytes: []byte("hello-wasi"), Create: true,
	})
	if err != nil {
		t.Fatalf("implement_investigate create standalone.txt failed: %v", err)
	}
	gotBytes, err := os.ReadFile(filepath.Join(wsDir, "standalone.txt"))
	if err != nil || string(gotBytes) != "hello-wasi" {
		t.Fatalf("standalone.txt = (%q, %v), want hello-wasi", string(gotBytes), err)
	}
	if _, err := store.PublishWrite(t.Context(), pythondocuments.PublishWriteRequest{
		Target: target, BaseRevision: res.CommittedRevision, Bytes: []byte("updated-wasi"),
	}); err != nil {
		t.Fatalf("implement_investigate replace standalone.txt failed: %v", err)
	}
	gotBytes, err = os.ReadFile(filepath.Join(wsDir, "standalone.txt"))
	if err != nil || string(gotBytes) != "updated-wasi" {
		t.Fatalf("replaced standalone.txt = (%q, %v), want updated-wasi", string(gotBytes), err)
	}

	// 2. Missing progress prerequisite fails PublishWrite with PROGRESS_MISSING and bridge surfaces it.
	noProgressTC := baseTC
	noProgressTC.Effects.CheckMutationProgress = func(context.Context, string, string) error {
		return &toolrejection.ToolReject{Code: "PROGRESS_MISSING"}
	}
	npRoots, _ := buildPythonRoots(t.Context(), boundary, noProgressTC, "command", false)
	npStore := pythondocuments.NewHostDocumentStore(npRoots, nil, native.NewPythonMutationDoor(noProgressTC, npRoots))
	_, npErr := npStore.PublishWrite(t.Context(), pythondocuments.PublishWriteRequest{
		Target:       pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "ws", RelPath: "report.xlsx"},
		BaseRevision: pythondocuments.DocumentRevision{Absent: true}, Bytes: []byte("xlsx-bytes"), Create: true,
	})
	if reject := toolrejection.AsToolReject(npErr); reject == nil || reject.Code != "PROGRESS_MISSING" {
		t.Fatalf("missing-progress PublishWrite err = %v, want PROGRESS_MISSING", npErr)
	}
	if _, statErr := os.Stat(filepath.Join(wsDir, "report.xlsx")); !os.IsNotExist(statErr) {
		t.Fatalf("report.xlsx should not exist when PROGRESS_MISSING rejected write: %v", statErr)
	}
	bridged := commandPythonResponseFromTool(command.PythonExecutionRequest{}, &portablepython.ToolResponse{
		ExecutionID: "exec-np", ReceiptID: "rcpt-np", ExitCode: 0, CleanCompletion: false,
		Settlement: &pythonruntime.SettlementReport{CleanCompletion: false, PartialFailure: npErr, PartialFailureError: npErr.Error()},
	})
	if bridged.StopReject.MachineErrorCode() != "PROGRESS_MISSING" || bridged.EffectCertainty != toolcontract.EffectUnknown {
		t.Fatalf("bridged PROGRESS_MISSING response = %+v", bridged)
	}

	// 3. Denied surface (implement_dispatch) preserves write-scope refusal.
	dispatchTC := baseTC
	dispatchTC.Turn.TurnSurfaceID = toolcontract.SurfaceImplementDispatch
	dispRoots, _ := buildPythonRoots(t.Context(), boundary, dispatchTC, "verify", false)
	dispStore := pythondocuments.NewHostDocumentStore(dispRoots, nil, native.NewPythonMutationDoor(dispatchTC, dispRoots))
	if _, dispErr := dispStore.PublishWrite(t.Context(), pythondocuments.PublishWriteRequest{
		Target:       pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "ws", RelPath: "denied.txt"},
		BaseRevision: pythondocuments.DocumentRevision{Absent: true}, Bytes: []byte("nope"), Create: true,
	}); dispErr == nil {
		t.Fatal("expected implement_dispatch product write to be denied")
	}
}

func TestCommandPythonSettlementPreservesEffectsAndOwnership(t *testing.T) {
	for _, tool := range []string{"command", "verify"} {
		t.Run(tool, func(t *testing.T) {
			evidence := pythonadmission.NewMemoryEvidenceStore()
			evidence.RecordHTTP(pythonadmission.HTTPRecord{Status: 204})
			evidence.RecordHTTP(pythonadmission.HTTPRecord{Status: 200, PartialFailure: true})
			cause := &toolrejection.ToolReject{Code: "EDIT_HEALTH_FAILED", BeforeEffect: true, NoFallback: true, Data: map[string]any{"path": "x.go", "diagnostic": "invalid syntax"}}
			response := &portablepython.ToolResponse{
				AdmissionEvidence: evidence,
				Stop:              &pythonruntime.TerminalStop{Code: pythonruntime.StopCode(cause.Code), OperationID: "publish"},
				Settlement:        &pythonruntime.SettlementReport{Published: []pythonruntime.PublishedChange{{Target: pythonruntime.CanonicalTarget{RelPath: "ok.txt"}}}, PartialFailure: cause},
			}
			request := command.PythonExecutionRequest{InitiatingTool: tool}
			for _, stop := range []*pythonruntime.TerminalStop{response.Stop, nil} {
				response.Stop = stop
				result := commandPythonResponseFromTool(request, response)
				rejection := result.StopReject
				if result.EffectCertainty != toolcontract.EffectUnknown || rejection.MachineErrorCode() != cause.Code || rejection.BeforeEffect || !rejection.NoFallback {
					t.Fatalf("lost rejection or effects: %+v", result)
				}
				facts := rejection.Data
				if facts["tool"] != tool || facts["diagnostic"] != "invalid syntax" || facts["prior_completed_effects"] != 2 || facts["prior_uncertain_effects"] != 2 || facts["stopped_operation"] != "workspace publication" {
					t.Fatalf("lost stage metadata: %+v", facts)
				}
				facts["path"] = "changed"
				if len(cause.Data) != 2 || cause.Data["path"] != "x.go" || !cause.BeforeEffect {
					t.Fatalf("modified original rejection: %+v", cause)
				}
			}
		})
	}
}
