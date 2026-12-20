//go:build !paintedwolf_release

package pythonruntime

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func (r *WazeroRuntime) variantCompiled(metered bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if metered {
		return r.metered.mod != nil
	}
	return r.unmetered.mod != nil
}

func TestWazeroRuntimeCompilesOnlyExecutedVariant(t *testing.T) {
	ctx := context.Background()

	t.Run("metered execution skips unmetered compile and enforces fuel", func(t *testing.T) {
		rt, err := NewWazeroRuntime(ctx, RuntimeConfig{
			Backend:            BackendWazeroCompiler,
			WasmBytes:          wasmCountedLoopModule(100),
			EnforceImportAudit: true,
		})
		testutil.FailErr(t, "new wazero runtime", err)
		defer func() { _ = rt.Close(ctx) }()

		if rt.variantCompiled(false) || rt.variantCompiled(true) {
			t.Fatalf("expected lazy compilation before Execute, got unmetered=%v metered=%v",
				rt.variantCompiled(false), rt.variantCompiled(true))
		}
		ws := &stubWorkspaceAdapter{}
		res, err := rt.Execute(ctx, Invocation{
			ExecutionID: "metered-fuel",
			Mode:        ModeCode,
			Code:        "pass",
			Workspace:   ws,
			Limits:      ResourceLimits{MaxGuestWork: 50},
		})
		testutil.FailErr(t, "execute metered", err)
		if res.CleanCompletion || res.Stop == nil || res.Stop.Code != StopWorkLimitExceeded {
			t.Fatalf("expected StopWorkLimitExceeded, got clean=%v stop=%+v", res.CleanCompletion, res.Stop)
		}
		if rt.variantCompiled(false) {
			t.Fatal("metered execution unexpectedly compiled the unmetered module")
		}
		if !rt.variantCompiled(true) {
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
		if !rt.variantCompiled(false) {
			t.Fatal("unmetered execution did not compile the unmetered module")
		}
		if rt.variantCompiled(true) {
			t.Fatal("unmetered execution unexpectedly compiled the metered module")
		}
	})

	t.Run("invalid wasm header fails at construction", func(t *testing.T) {
		_, err := NewWazeroRuntime(ctx, RuntimeConfig{
			Backend:   BackendWazeroCompiler,
			WasmBytes: []byte{0x00, 0x61, 0x73, 0x6d, 0xff},
		})
		if !errors.Is(err, ErrInvalidWasmModule) {
			t.Fatalf("invalid wasm error = %v, want ErrInvalidWasmModule", err)
		}
	})

	t.Run("denied import fails at construction before execution", func(t *testing.T) {
		denied := wasmWithFuncImport("wasi_snapshot_preview1", "proc_raise")
		_, err := NewWazeroRuntime(ctx, RuntimeConfig{
			Backend:            BackendWazeroCompiler,
			WasmBytes:          denied,
			EnforceImportAudit: true,
		})
		if !errors.Is(err, ErrImportAuditFailed) {
			t.Fatalf("denied import error = %v, want ErrImportAuditFailed", err)
		}
	})

	t.Run("compile failure before execution produces no guest effects", func(t *testing.T) {
		// Valid framing and clean imports, but invalid opcode 0xfe in function body.
		badBody := wasmWithInvalidCodeBody()
		rt, err := NewWazeroRuntime(ctx, RuntimeConfig{
			Backend:            BackendWazeroCompiler,
			WasmBytes:          badBody,
			EnforceImportAudit: true,
		})
		testutil.FailErr(t, "construct runtime with valid framing", err)
		defer func() { _ = rt.Close(ctx) }()

		ws := &stubWorkspaceAdapter{}
		res, err := rt.Execute(ctx, Invocation{
			ExecutionID: "compile-fail",
			Mode:        ModeCode,
			Code:        "pass",
			Workspace:   ws,
		})
		if err == nil || res != nil {
			t.Fatalf("expected compile error and nil result, got res=%+v err=%v", res, err)
		}
		if ws.settled {
			t.Fatal("workspace settled despite compile failure before execution")
		}
	})
}

func TestWazeroRuntimeCancelledCallerSkipsPreparationAndAllowsLaterCompile(t *testing.T) {
	for _, tc := range []struct {
		name         string
		maxGuestWork uint64
		metered      bool
	}{
		{name: "metered", maxGuestWork: 1000, metered: true},
		{name: "unmetered", maxGuestWork: 0, metered: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			rt, err := NewWazeroRuntime(ctx, RuntimeConfig{
				Backend:            BackendWazeroCompiler,
				WasmBytes:          wasmFreshCounterModule(),
				EnforceImportAudit: true,
			})
			testutil.FailErr(t, "new wazero runtime", err)
			defer func() { _ = rt.Close(ctx) }()

			cancelledCtx, cancel := context.WithCancel(ctx)
			cancel()
			ws := &stubWorkspaceAdapter{}
			res, err := rt.Execute(cancelledCtx, Invocation{
				ExecutionID: "already-cancelled",
				Mode:        ModeCode,
				Code:        "pass",
				Workspace:   ws,
				Limits:      ResourceLimits{MaxGuestWork: tc.maxGuestWork},
			})
			testutil.FailErr(t, "execute with cancelled context", err)
			if res.CleanCompletion || res.Stop == nil || res.Stop.Code != StopCancelled {
				t.Fatalf("cancelled caller outcome: clean=%v stop=%+v, want StopCancelled", res.CleanCompletion, res.Stop)
			}
			if !ws.settled || ws.settledClean {
				t.Fatalf("cancelled caller workspace settle: settled=%v clean=%v", ws.settled, ws.settledClean)
			}
			if rt.variantCompiled(false) || rt.variantCompiled(true) {
				t.Fatalf("cancelled caller compiled a variant: unmetered=%v metered=%v",
					rt.variantCompiled(false), rt.variantCompiled(true))
			}

			liveWS := &stubWorkspaceAdapter{}
			liveRes, err := rt.Execute(ctx, Invocation{
				ExecutionID: "later-live",
				Mode:        ModeCode,
				Code:        "pass",
				Workspace:   liveWS,
				Limits:      ResourceLimits{MaxGuestWork: tc.maxGuestWork},
			})
			testutil.FailErr(t, "execute later live caller", err)
			if !liveRes.CleanCompletion || liveRes.ExitCode != 0 || !liveWS.settledClean {
				t.Fatalf("later live caller failed: exit=%d clean=%v settledClean=%v",
					liveRes.ExitCode, liveRes.CleanCompletion, liveWS.settledClean)
			}
			if !rt.variantCompiled(tc.metered) || rt.variantCompiled(!tc.metered) {
				t.Fatalf("unexpected compiled variants after live call: unmetered=%v metered=%v",
					rt.variantCompiled(false), rt.variantCompiled(true))
			}
		})
	}
}

func TestWazeroRuntimeCloseLifecycleCoherence(t *testing.T) {
	for _, tc := range []struct {
		name         string
		maxGuestWork uint64
		metered      bool
	}{
		{name: "overlap with metered preparation", maxGuestWork: 1000, metered: true},
		{name: "overlap with unmetered preparation", maxGuestWork: 0, metered: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			rt, err := NewWazeroRuntime(ctx, RuntimeConfig{
				Backend:            BackendWazeroCompiler,
				WasmBytes:          wasmFreshCounterModule(),
				EnforceImportAudit: true,
			})
			testutil.FailErr(t, "new wazero runtime", err)

			entered := make(chan struct{})
			release := make(chan struct{})
			hook := func(context.Context) {
				close(entered)
				<-release
			}
			if tc.metered {
				rt.prepareMeteredHook = hook
			} else {
				rt.prepareUnmeteredHook = hook
			}

			execDone := make(chan error, 1)
			go func() {
				_, execErr := rt.Execute(ctx, Invocation{
					ExecutionID: "overlap-exec",
					Mode:        ModeCode,
					Code:        "pass",
					Limits:      ResourceLimits{MaxGuestWork: tc.maxGuestWork},
				})
				execDone <- execErr
			}()
			<-entered

			var closeWG sync.WaitGroup
			closeErrs := make([]error, 2)
			for i := range closeErrs {
				closeWG.Add(1)
				go func(idx int) {
					defer closeWG.Done()
					closeErrs[idx] = rt.Close(ctx)
				}(i)
			}
			rt.mu.Lock()
			for !rt.closed {
				rt.cond.Wait()
			}
			rt.mu.Unlock()
			close(release)

			execErr := <-execDone
			closeWG.Wait()
			if !errors.Is(execErr, ErrRuntimeClosed) {
				t.Fatalf("overlapping Execute error = %v, want ErrRuntimeClosed", execErr)
			}
			for i, cErr := range closeErrs {
				testutil.FailErr(t, "concurrent Close", cErr)
				_ = i
			}
			testutil.FailErr(t, "idempotent repeat Close", rt.Close(ctx))

			ws := &stubWorkspaceAdapter{}
			afterRes, afterErr := rt.Execute(ctx, Invocation{
				ExecutionID: "after-close",
				Mode:        ModeCode,
				Code:        "pass",
				Workspace:   ws,
				Limits:      ResourceLimits{MaxGuestWork: tc.maxGuestWork},
			})
			if !errors.Is(afterErr, ErrRuntimeClosed) || afterRes != nil || ws.settled {
				t.Fatalf("Execute after Close: res=%+v err=%v settled=%v, want ErrRuntimeClosed", afterRes, afterErr, ws.settled)
			}
		})
	}
}

func TestParseWasmFuncImportsMatchesCompiledOracle(t *testing.T) {
	ctx := context.Background()
	policy := DefaultWASIImportPolicy()

	for _, tc := range []struct {
		name string
		wasm []byte
	}{
		{name: "no imports", wasm: wasmFreshCounterModule()},
		{name: "allowed func import", wasm: wasmWithFuncImport("wasi_snapshot_preview1", "args_sizes_get")},
		{name: "denied func import", wasm: wasmWithFuncImport("wasi_snapshot_preview1", "proc_raise")},
		{name: "undeclared func import", wasm: wasmWithFuncImport("custom_env", "host_probe")},
		{name: "mixed func table memory global imports", wasm: wasmWithMixedImports()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			direct, err := auditWasmBytes(tc.wasm, policy)
			testutil.FailErr(t, "direct import audit", err)
			oracle, err := AuditModuleImports(ctx, tc.wasm, policy)
			testutil.FailErr(t, "compiled oracle import audit", err)

			if direct.Passed != oracle.Passed ||
				!slices.Equal(direct.Observed, oracle.Observed) ||
				!slices.Equal(direct.Allowed, oracle.Allowed) ||
				!slices.Equal(direct.Denied, oracle.Denied) ||
				!slices.Equal(direct.Undeclared, oracle.Undeclared) {
				t.Fatalf("direct audit %+v != compiled oracle %+v", direct, oracle)
			}
		})
	}

	t.Run("trailing byte in import section is rejected", func(t *testing.T) {
		// Section 2 claiming 0 imports plus 1 trailing garbage byte.
		malformed := []byte{
			0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
			0x02, 0x02, 0x00, 0x7f,
		}
		if _, err := parseWasmFuncImports(malformed); !errors.Is(err, ErrInvalidWasmModule) {
			t.Fatalf("trailing import byte error = %v, want ErrInvalidWasmModule", err)
		}
	})
}

func wasmWithFuncImport(module, name string) []byte {
	var imp bytes.Buffer
	imp.WriteByte(0x01) // 1 import
	writeWasmString(&imp, module)
	writeWasmString(&imp, name)
	imp.Write([]byte{0x00, 0x00}) // func, type 0

	var out bytes.Buffer
	out.Write([]byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00})
	// Type section: 1 type () -> ()
	out.Write([]byte{0x01, 0x04, 0x01, 0x60, 0x00, 0x00})
	// Import section
	out.WriteByte(0x02)
	writeULEB128(&out, uint32(imp.Len()))
	out.Write(imp.Bytes())
	return out.Bytes()
}

func wasmWithMixedImports() []byte {
	var imp bytes.Buffer
	imp.WriteByte(0x04) // 4 imports: table, memory, global, func
	writeWasmString(&imp, "env")
	writeWasmString(&imp, "tbl")
	imp.Write([]byte{0x01, 0x70, 0x00, 0x01}) // table funcref min=1
	writeWasmString(&imp, "env")
	writeWasmString(&imp, "mem")
	imp.Write([]byte{0x02, 0x00, 0x01}) // memory min=1
	writeWasmString(&imp, "env")
	writeWasmString(&imp, "glob")
	imp.Write([]byte{0x03, 0x7f, 0x00}) // global i32 const
	writeWasmString(&imp, "wasi_snapshot_preview1")
	writeWasmString(&imp, "fd_write")
	imp.Write([]byte{0x00, 0x00}) // func type 0

	var out bytes.Buffer
	out.Write([]byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00})
	out.Write([]byte{0x01, 0x04, 0x01, 0x60, 0x00, 0x00})
	out.WriteByte(0x02)
	writeULEB128(&out, uint32(imp.Len()))
	out.Write(imp.Bytes())
	return out.Bytes()
}

func wasmWithInvalidCodeBody() []byte {
	return []byte{
		0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00,
		0x01, 0x04, 0x01, 0x60, 0x00, 0x00, // type () -> ()
		0x03, 0x02, 0x01, 0x00, // func 0 -> type 0
		0x0a, 0x05, 0x01, 0x03, 0x00, 0xfe, 0x0b, // code: invalid opcode 0xfe
	}
}

func writeWasmString(buf *bytes.Buffer, s string) {
	writeULEB128(buf, uint32(len(s)))
	buf.WriteString(s)
}
