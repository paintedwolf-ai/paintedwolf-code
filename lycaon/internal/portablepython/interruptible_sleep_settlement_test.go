package portablepython_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime/debug"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
)

func TestCPythonWASISleepDeadlineDiscardsStagedWrite(t *testing.T) {
	image, engine := requireLiveNativeEngineEnv(t)
	for _, backend := range []pythonruntime.BackendKind{pythonruntime.BackendWazeroCompiler, pythonruntime.BackendNativeAOT} {
		t.Run(string(backend), func(t *testing.T) {
			root := t.TempDir()
			receipts, err := portablepython.NewFileReceiptStore(t.TempDir())
			testutil.FailErr(t, "open receipts", err)
			service, err := portablepython.NewService(t.Context(), portablepython.ServiceConfig{
				Backend: backend, ImageDir: image, EngineDir: engine, ReceiptSink: receipts, ScratchRoot: t.TempDir(),
			})
			testutil.FailErr(t, "create service", err)
			t.Cleanup(func() {
				testutil.FailErr(t, "close service", service.Close(context.Background()))
				if backend == pythonruntime.BackendWazeroCompiler {
					debug.FreeOSMemory()
				}
			})
			roots := []pythondocuments.HostRootConfig{{ID: "ws", Dir: root}}
			// The reference backend compiles its metered module on the first run.
			// Budget that setup separately from the interrupted guest invocation.
			warm, err := service.ExecuteTool(t.Context(), portablepython.ToolRequest{
				Mode: pythonruntime.ModeCode, Code: "pass", Roots: roots,
				Limits: pythonruntime.ResourceLimits{Timeout: 15 * time.Minute},
			})
			testutil.FailErr(t, "warm execution backend", err)
			if !warm.CleanCompletion {
				t.Fatalf("warm %s backend: exit=%d stop=%+v stderr=%q", backend, warm.ExitCode, warm.Stop, warm.Stderr)
			}
			const path = "interrupted.txt"
			result, err := service.ExecuteTool(t.Context(), portablepython.ToolRequest{
				Mode: pythonruntime.ModeCode, Code: "import time\nwith open('interrupted.txt','w') as out: out.write('pending')\ntime.sleep(30)",
				Roots: roots, MutationDoor: native.NewPythonMutationDoor(tools.ToolContext{}, roots),
				Policy: func(context.Context, pythonruntime.ReachedOperation) pythonadmission.PolicyDecision {
					return pythonadmission.PolicyDecision{Kind: pythonruntime.DecisionAllow}
				},
				Limits: pythonruntime.ResourceLimits{Timeout: 3 * time.Second},
			})
			testutil.FailErr(t, "execute write and sleep", err)
			if result.Backend != backend || result.CleanCompletion || result.Stop == nil || result.Stop.Code != policycode.PythonCancelled {
				t.Fatalf("backend %s failed to record an interrupted execution", result.Backend)
			}
			settled := result.Settlement
			if settled == nil || settled.CleanCompletion || len(settled.Published) != 0 || len(settled.Discarded) != 1 || settled.Discarded[0].RelPath != path {
				t.Fatalf("interrupted write settlement: %+v", settled)
			}
			if _, err := os.Stat(filepath.Join(root, path)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("interrupted write reached the workspace")
			}
			rows, err := receipts.LoadExecutions()
			testutil.FailErr(t, "read execution receipt", err)
			if len(rows) != 2 || rows[1].ExecutionID != result.ExecutionID || rows[1].CleanCompletion || rows[1].Stop == nil || rows[1].Stop.Code != policycode.PythonCancelled {
				t.Fatal("durable execution omitted interrupted settlement")
			}
			publications, err := receipts.LoadPublications(result.ExecutionID)
			testutil.FailErr(t, "read publication receipts", err)
			if len(publications) != 0 {
				t.Fatal("interrupted write produced a publication receipt")
			}
		})
	}
}
