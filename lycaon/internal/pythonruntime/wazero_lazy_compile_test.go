//go:build !paintedwolf_release

package pythonruntime

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestWazeroRuntimeCompilesOnlyExecutedVariant(t *testing.T) {
	ctx := context.Background()

	t.Run("metered execution skips unmetered compile", func(t *testing.T) {
		rt, err := NewWazeroRuntime(ctx, RuntimeConfig{
			Backend:            BackendWazeroCompiler,
			WasmBytes:          wasmFreshCounterModule(),
			EnforceImportAudit: true,
		})
		testutil.FailErr(t, "new wazero runtime", err)
		defer func() { _ = rt.Close(ctx) }()

		if rt.compiled != nil || rt.compiledMetered != nil {
			t.Fatalf("expected lazy compilation before Execute, got unmetered=%v metered=%v", rt.compiled != nil, rt.compiledMetered != nil)
		}
		res, err := rt.Execute(ctx, Invocation{
			ExecutionID: "metered-only",
			Mode:        ModeCode,
			Code:        "pass",
			Limits:      ResourceLimits{MaxGuestWork: 1000},
		})
		testutil.FailErr(t, "execute metered", err)
		if !res.CleanCompletion || res.ExitCode != 0 {
			t.Fatalf("metered execution failed: exit=%d clean=%v diag=%v", res.ExitCode, res.CleanCompletion, res.Diagnostics)
		}
		if rt.compiled != nil {
			t.Fatal("metered execution unexpectedly compiled the unmetered module")
		}
		if rt.compiledMetered == nil {
			t.Fatal("metered execution did not retain its compiled metered module")
		}
	})

	t.Run("unmetered execution skips metered compile", func(t *testing.T) {
		rt, err := NewWazeroRuntime(ctx, RuntimeConfig{
			Backend:            BackendWazeroCompiler,
			WasmBytes:          wasmFreshCounterModule(),
			EnforceImportAudit: true,
		})
		testutil.FailErr(t, "new wazero runtime", err)
		defer func() { _ = rt.Close(ctx) }()

		res, err := rt.Execute(ctx, Invocation{
			ExecutionID: "unmetered-only",
			Mode:        ModeCode,
			Code:        "pass",
		})
		testutil.FailErr(t, "execute unmetered", err)
		if !res.CleanCompletion || res.ExitCode != 0 {
			t.Fatalf("unmetered execution failed: exit=%d clean=%v diag=%v", res.ExitCode, res.CleanCompletion, res.Diagnostics)
		}
		if rt.compiled == nil {
			t.Fatal("unmetered execution did not compile the unmetered module")
		}
		if rt.compiledMetered != nil {
			t.Fatal("unmetered execution unexpectedly compiled the metered module")
		}
	})

	t.Run("invalid wasm fails at construction", func(t *testing.T) {
		_, err := NewWazeroRuntime(ctx, RuntimeConfig{
			Backend:   BackendWazeroCompiler,
			WasmBytes: []byte{0x00, 0x61, 0x73, 0x6d, 0xff},
		})
		if err == nil || !strings.Contains(err.Error(), "compile wasm module") {
			t.Fatalf("invalid wasm error = %v, want compile wasm module error", err)
		}
	})
}
