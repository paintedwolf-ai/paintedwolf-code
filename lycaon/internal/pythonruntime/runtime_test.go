package pythonruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestStopLatchAndSealedWriter(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	latch := NewStopLatch(cancel)
	var dst bytes.Buffer
	sw := NewSealedWriter(&dst, latch, 0)

	n, err := sw.Write([]byte("hello "))
	testutil.FailErr(t, "write before stop", err)
	if n != 6 {
		t.Fatalf("wrote %d bytes, want 6", n)
	}

	first := latch.Trigger(TerminalStop{
		Code:        policycode.CommandEffectNotAllowed,
		Reason:      "blocked write",
		OperationID: "op-1",
	})
	if !first {
		t.Fatal("first Trigger returned false")
	}
	if second := latch.Trigger(TerminalStop{Code: policycode.PythonCancelled}); second {
		t.Fatal("second Trigger returned true; first stop must win")
	}
	if ctx.Err() == nil {
		t.Fatal("StopLatch.Trigger did not cancel execution context")
	}
	if !sw.Sealed() {
		t.Fatal("SealedWriter was not sealed by StopLatch.Trigger")
	}
	if got := latch.Stop(); got == nil || got.Code != policycode.CommandEffectNotAllowed || got.OperationID != "op-1" {
		t.Fatalf("unexpected latched stop: %+v", got)
	}

	n, err = sw.Write([]byte("post-stop bytes"))
	if !errors.Is(err, ErrStreamSealed) {
		t.Fatalf("post-stop write err = %v, want ErrStreamSealed", err)
	}
	if n != 0 {
		t.Fatalf("post-stop write delivered %d bytes, want 0", n)
	}
	if dst.String() != "hello " {
		t.Fatalf("downstream received %q, want %q", dst.String(), "hello ")
	}
	if sw.WrittenBytes() != 6 || sw.DroppedBytes() != 15 {
		t.Fatalf("written=%d dropped=%d, want 6 and 15", sw.WrittenBytes(), sw.DroppedBytes())
	}
}

func TestStopLatchPublishesCauseBeforeSealers(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	latch := NewStopLatch(cancel)
	stamping, resume := make(chan struct{}), make(chan struct{})
	latch.now = func() time.Time {
		close(stamping)
		<-resume
		return time.Unix(1, 0)
	}
	sealed := make(chan *TerminalStop, 3)
	seal := func() {
		sealed <- latch.Stop()
		if latch.Trigger(TerminalStop{Code: policycode.PythonCancelled}) {
			t.Error("a sealer replaced the first stop")
		}
	}
	latch.RegisterSealer(seal)
	done := make(chan bool, 1)
	go func() { done <- latch.Trigger(TerminalStop{Code: policycode.PythonWorkLimitExceeded}) }()
	<-stamping
	premature := latch.Stopped()
	registered := make(chan struct{})
	go func() {
		latch.RegisterSealer(seal)
		close(registered)
	}()
	close(resume)
	<-registered
	won := <-done
	latch.RegisterSealer(seal)
	if premature || !won || ctx.Err() == nil || len(sealed) != 3 {
		t.Fatalf("premature=%v won=%v cancelled=%v sealed=%d", premature, won, ctx.Err(), len(sealed))
	}
	for range 3 {
		if cause := <-sealed; cause == nil || cause.Code != policycode.PythonWorkLimitExceeded || cause.LatchedAt.IsZero() {
			t.Fatalf("sealer observed incomplete cause: %+v", cause)
		}
	}
}

func TestSealedWriterOutputLimit(t *testing.T) {
	_, cancel := context.WithCancel(context.Background())
	defer cancel()

	latch := NewStopLatch(cancel)
	var dst bytes.Buffer
	sw := NewSealedWriter(&dst, latch, 5)

	n, err := sw.Write([]byte("12345678"))
	if !errors.Is(err, ErrOutputLimitExceeded) {
		t.Fatalf("over-cap write err = %v, want ErrOutputLimitExceeded", err)
	}
	if n != 5 || dst.String() != "12345" {
		t.Fatalf("wrote %d (%q), want 5 (%q)", n, dst.String(), "12345")
	}
	if !latch.Stopped() || latch.Stop().Code != policycode.PythonOutputLimitExceeded {
		t.Fatalf("expected policycode.PythonOutputLimitExceeded, got %+v", latch.Stop())
	}
	if _, err := sw.Write([]byte("more")); !errors.Is(err, ErrStreamSealed) {
		t.Fatalf("subsequent write err = %v, want ErrStreamSealed", err)
	}
}

func TestImageManifestLoadAndVerify(t *testing.T) {
	dir := t.TempDir()
	wasmPath := filepath.Join(dir, "python.wasm")
	stdlibDir := filepath.Join(dir, "stdlib")
	packagesDir := filepath.Join(dir, "packages")

	testutil.FailErr(t, "mkdir stdlib", os.MkdirAll(stdlibDir, 0o755))
	testutil.FailErr(t, "mkdir packages", os.MkdirAll(packagesDir, 0o755))
	testutil.FailErr(t, "write wasm", os.WriteFile(wasmPath, wasmFreshCounterModule(), 0o644))
	testutil.FailErr(t, "write stdlib file", os.WriteFile(filepath.Join(stdlibDir, "os.py"), []byte("# stdlib\n"), 0o644))
	testutil.FailErr(t, "write pkg file", os.WriteFile(filepath.Join(packagesDir, "demo.py"), []byte("X = 1\n"), 0o644))

	wasmHash, err := HashFile(wasmPath)
	testutil.FailErr(t, "hash wasm", err)
	stdlibHash, err := testutil.HashTree(stdlibDir)
	testutil.FailErr(t, "hash stdlib", err)
	pkgTreeHash, err := testutil.HashTree(packagesDir)
	testutil.FailErr(t, "hash packages tree", err)

	manifest := &ImageManifest{
		SchemaVersion: ImageManifestSchemaVersion,
		ImageID:       "py312-wasi-test",
		BuiltAt:       "2026-11-26T00:00:00Z",
		Target:        "wasm32-wasi",
		Interpreter: InterpreterSpec{
			Name:         "cpython",
			Version:      "3.12.0",
			WasmPath:     "python.wasm",
			WasmSHA256:   wasmHash,
			StdlibPath:   "stdlib",
			StdlibSHA256: stdlibHash,
		},
		PackagesRoot:       "packages",
		PackagesTreeSHA256: pkgTreeHash,
		Distributions: []DistributionSpec{
			{
				Name:           "demo",
				NormalizedName: "demo",
				Version:        "1.0.0",
				Public:         true,
				Imports:        []string{"demo"},
			},
		},
	}

	manifestPath := filepath.Join(dir, "manifest.json")
	raw, err := json.MarshalIndent(manifest, "", "  ")
	testutil.FailErr(t, "marshal manifest", err)
	testutil.FailErr(t, "write manifest", os.WriteFile(manifestPath, raw, 0o644))

	loaded, err := LoadImageManifest(manifestPath)
	testutil.FailErr(t, "load manifest", err)
	testutil.FailErr(t, "verify clean image", VerifyImage(dir, loaded))

	// Unlisted file under packages/ must fail packages_tree_sha256 verification.
	extraPath := filepath.Join(packagesDir, "unlisted.py")
	testutil.FailErr(t, "write unlisted pkg file", os.WriteFile(extraPath, []byte("EVIL = 1\n"), 0o644))
	if err := VerifyImage(dir, loaded); err == nil || !strings.Contains(err.Error(), "packages_root tree sha256 mismatch") {
		t.Fatalf("expected packages_root tree sha256 mismatch, got %v", err)
	}
	testutil.FailErr(t, "remove unlisted pkg file", os.Remove(extraPath))

	// Native binary injection must fail verification.
	soPath := filepath.Join(dir, "bad.so")
	testutil.FailErr(t, "write native binary", os.WriteFile(soPath, []byte("ELF"), 0o644))
	if err := VerifyImage(dir, loaded); err == nil || !strings.Contains(err.Error(), "native binaries forbidden") {
		t.Fatalf("expected native binary rejection, got %v", err)
	}
	testutil.FailErr(t, "remove native binary", os.Remove(soPath))

	// Tampered wasm must fail digest check.
	testutil.FailErr(t, "tamper wasm", os.WriteFile(wasmPath, []byte("corrupted"), 0o644))
	if err := VerifyImage(dir, loaded); err == nil || !strings.Contains(err.Error(), "wasm sha256 mismatch") {
		t.Fatalf("expected wasm sha256 mismatch, got %v", err)
	}
}

func TestImportAudit(t *testing.T) {
	ctx := context.Background()
	policy := DefaultWASIImportPolicy()

	allowedReport, err := AuditModuleImports(ctx, wasmModuleWithImport("wasi_snapshot_preview1", "proc_exit"), policy)
	testutil.FailErr(t, "audit allowed", err)
	if !allowedReport.Passed || len(allowedReport.Allowed) != 1 {
		t.Fatalf("expected allowed pass, got %+v", allowedReport)
	}

	sockReport, err := AuditModuleImports(ctx, wasmModuleWithImport("wasi_snapshot_preview1", "sock_accept"), policy)
	testutil.FailErr(t, "audit mediated socket stub", err)
	if !sockReport.Passed || len(sockReport.Mediated) != 1 || sockReport.Mediated[0].Authority != "none" {
		t.Fatalf("expected mediated no-authority sock_accept, got %+v", sockReport)
	}

	deniedReport, err := AuditModuleImports(ctx, wasmModuleWithImport("wasi_snapshot_preview1", "proc_raise"), policy)
	testutil.FailErr(t, "audit denied", err)
	if deniedReport.Passed || len(deniedReport.Denied) != 1 {
		t.Fatalf("expected denied failure, got %+v", deniedReport)
	}

	undeclaredReport, err := AuditModuleImports(ctx, wasmModuleWithImport("env", "host_escape"), policy)
	testutil.FailErr(t, "audit undeclared", err)
	if undeclaredReport.Passed || len(undeclaredReport.Undeclared) != 1 {
		t.Fatalf("expected undeclared failure, got %+v", undeclaredReport)
	}
	imported := undeclaredReport.Undeclared[0]
	if imported.Disposition != ImportDenied || imported.Authority != "none" || imported.FailureMode == "" {
		t.Fatalf("undeclared import report lacks the host denial decision: %+v", imported)
	}
}

func TestWasmAuditPrecedesCompilation(t *testing.T) {
	ctx := t.Context()
	policy := DefaultWASIImportPolicy()
	for _, name := range []string{"proc_exit", "sock_accept", "proc_raise"} {
		raw := wasmModuleWithImport("wasi_snapshot_preview1", name)
		oracle, err := AuditModuleImports(ctx, raw, policy)
		testutil.FailErr(t, "compile audit oracle", err)
		rt, err := NewWazeroRuntime(ctx, RuntimeConfig{WasmBytes: raw, EnforceImportAudit: true})
		if !oracle.Passed {
			if err == nil || rt != nil {
				t.Fatalf("admitted denied import %s", name)
			}
			continue
		}
		testutil.FailErr(t, "audit import", err)
		if rt.compiled != nil || rt.compiledMetered != nil || !slices.Equal(oracle.Observed, rt.ImportAudit().Observed) {
			t.Fatalf("unexpected constructor audit for %s", name)
		}
		testutil.FailErr(t, "close uncompiled runtime", rt.Close(ctx))
		if _, err := rt.Execute(ctx, Invocation{}); !errors.Is(err, ErrRuntimeClosed) {
			t.Fatalf("closed runtime admission: %v", err)
		}
	}
	valid := wasmModuleWithImport("env", "test")
	for _, raw := range [][]byte{
		wasmModuleWithImport("env", string([]byte{0xff})),
		append(valid, wasmSection(2, []byte{0})...),
		append(wasmStartModule(1, nil)[:8], wasmSection(2, []byte{0, 1})...),
	} {
		if _, err := ParseWasmImportedFunctions(raw); err == nil {
			t.Fatal("accepted malformed import section")
		}
	}
}

func TestWazeroRuntimeFreshInstantiationAndSettle(t *testing.T) {
	ctx := context.Background()
	clk := testutil.NewFixedClock(time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC))
	rt, err := NewWazeroRuntime(ctx, RuntimeConfig{
		WasmBytes:          wasmFreshCounterModule(),
		EnforceImportAudit: true,
		WorkspaceMount:     "/test-ws",
		Clock:              clk,
		Entropy:            NewDeterministicEntropy(42),
	})
	testutil.FailErr(t, "new wazero runtime", err)
	defer rt.Close(ctx)

	for i := 0; i < 2; i++ {
		ws := &stubWorkspaceAdapter{}
		res, err := rt.Execute(ctx, Invocation{
			ExecutionID: "fresh-check",
			Mode:        ModeCode,
			Code:        "pass",
			Workspace:   ws,
		})
		testutil.FailErr(t, "execute fresh counter", err)
		if !res.CleanCompletion || res.ExitCode != 0 {
			t.Fatalf("run %d: expected clean exit 0, got exit=%d clean=%v diag=%v", i, res.ExitCode, res.CleanCompletion, res.Diagnostics)
		}
		if !ws.settled || !ws.settledClean {
			t.Fatalf("run %d: expected WorkspaceAdapter.Settle(true), got settled=%v clean=%v", i, ws.settled, ws.settledClean)
		}
	}
}

func TestWazeroRuntimeMemoryLimit(t *testing.T) {
	ctx := context.Background()

	// Static memory section exceeding DefaultMemoryLimitPages is rejected before compiling.
	if _, err := NewWazeroRuntime(ctx, RuntimeConfig{
		WasmBytes:               wasmStartModule(8, nil),
		DefaultMemoryLimitPages: 4,
	}); !errors.Is(err, ErrStaticMemoryOverLimit) {
		t.Fatalf("expected static memory limit rejection, got %v", err)
	}

	// Only growth past the limit stops with policycode.PythonMemoryLimitExceeded; a trap or
	// growth inside the limit is decided without reading error text.
	growOne := []byte{0x41, 0x01, 0x40, 0x00, 0x1a} // i32.const 1; memory.grow; drop
	oobLoad := []byte{0x41, 0x80, 0x80, 0x14, 0x28, 0x02, 0x00, 0x1a}
	for _, tc := range []struct {
		name       string
		module     []byte
		memoryStop bool
		clean      bool
	}{
		{"growth past the limit", wasmStartModule(1, slices.Concat([]byte{0x41, 0x08, 0x40, 0x00, 0x1a}, oobLoad)), true, false},
		{"out of bounds trap", wasmStartModule(1, oobLoad), false, false},
		{"growth inside the limit", wasmStartModule(1, slices.Concat(growOne, growOne, growOne)), false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt, err := NewWazeroRuntime(ctx, RuntimeConfig{WasmBytes: tc.module, WorkspaceMount: "/test-ws", DefaultMemoryLimitPages: 4})
			testutil.FailErr(t, "new wazero runtime with memory limit", err)
			defer rt.Close(ctx)
			ws := &stubWorkspaceAdapter{}
			res, err := rt.Execute(ctx, Invocation{ExecutionID: "memory-check", Mode: ModeCode, Code: "pass", Workspace: ws})
			testutil.FailErr(t, "execute memory fixture", err)
			if res.CleanCompletion != tc.clean || ws.settledClean != tc.clean {
				t.Fatalf("clean=%v workspace clean=%v, want %v (diag=%v)", res.CleanCompletion, ws.settledClean, tc.clean, res.Diagnostics)
			}
			if gotStop := res.Stop != nil && res.Stop.Code == policycode.PythonMemoryLimitExceeded; gotStop != tc.memoryStop {
				t.Fatalf("stop = %+v, want memory stop %v (diag=%v)", res.Stop, tc.memoryStop, res.Diagnostics)
			}
		})
	}

	// A run error whose text mentions memory is a generic failure.
	var res ExecutionResult
	latch := NewStopLatch(func() {})
	new(WazeroRuntime).classifyOutcome(ctx, latch, errors.New("guest ran out of memory: out of bounds"), &res)
	if res.Stop != nil || res.ExitCode != 1 || res.CleanCompletion {
		t.Fatalf("text-only memory error = %+v, want a generic failure", res)
	}
}

// wasmStartModule is a module with an exported, growable memory of minPages
// pages whose _start runs body.
func wasmStartModule(minPages byte, body []byte) []byte {
	mod := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	mod = append(mod, wasmSection(1, []byte{0x01, 0x60, 0x00, 0x00})...)
	mod = append(mod, wasmSection(3, []byte{0x01, 0x00})...)
	mod = append(mod, wasmSection(5, []byte{0x01, 0x00, minPages})...)
	exp := []byte{0x02}
	exp = append(exp, wasmString("memory")...)
	exp = append(exp, 0x02, 0x00)
	exp = append(exp, wasmString("_start")...)
	exp = append(exp, 0x00, 0x00)
	mod = append(mod, wasmSection(7, exp)...)
	fn := slices.Concat([]byte{0x00}, body, []byte{0x0b})
	code := []byte{0x01}
	code = append(code, encodeULEB128(uint32(len(fn)))...)
	code = append(code, fn...)
	return append(mod, wasmSection(10, code)...)
}

func TestWazeroRuntimeContextCancellation(t *testing.T) {
	ctx := context.Background()
	rt, err := NewWazeroRuntime(ctx, RuntimeConfig{
		WasmBytes: wasmInfiniteLoopModule(),
	})
	testutil.FailErr(t, "new wazero runtime for loop", err)
	defer rt.Close(ctx)

	ws := &stubWorkspaceAdapter{}
	res, err := rt.Execute(ctx, Invocation{
		ExecutionID: "cancel-check",
		Mode:        ModeCode,
		Code:        "while True: pass",
		Limits: ResourceLimits{
			Timeout: 50 * time.Millisecond,
		},
		Workspace: ws,
	})
	testutil.FailErr(t, "execute infinite loop", err)
	if res.CleanCompletion {
		t.Fatal("expected CleanCompletion=false on cancelled loop")
	}
	if res.Stop == nil || res.Stop.Code != policycode.PythonCancelled {
		t.Fatalf("expected policycode.PythonCancelled, got %+v", res.Stop)
	}
	if !ws.settled || ws.settledClean {
		t.Fatalf("expected WorkspaceAdapter.Settle(false), got settled=%v clean=%v", ws.settled, ws.settledClean)
	}
}

func TestBuildArgvAndClockEntropy(t *testing.T) {
	argv, err := BuildArgv(Invocation{Mode: ModeModule, Module: "unittest", Args: []string{"-v"}})
	testutil.FailErr(t, "build module argv", err)
	want := []string{"python3", "-I", "-B", "-m", "unittest", "-v"}
	if strings.Join(argv, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("argv = %v, want %v", argv, want)
	}

	if _, err := BuildArgv(Invocation{Mode: ModeCode}); err == nil {
		t.Fatal("expected error for empty code")
	}

	clk := testutil.NewFixedClock(time.Unix(1700000000, 0))
	clk.Advance(250 * time.Millisecond)
	if clk.MonotonicNanos() != int64(250*time.Millisecond) {
		t.Fatalf("monotonic = %d, want %d", clk.MonotonicNanos(), int64(250*time.Millisecond))
	}

	e1 := NewDeterministicEntropy(99)
	e2 := NewDeterministicEntropy(99)
	b1, b2 := make([]byte, 16), make([]byte, 16)
	_, err = e1.Reader().Read(b1)
	testutil.FailErr(t, "read entropy 1", err)
	_, err = e2.Reader().Read(b2)
	testutil.FailErr(t, "read entropy 2", err)
	if !bytes.Equal(b1, b2) {
		t.Fatal("deterministic entropy with identical seed diverged")
	}
}

// --- Test helpers & minimal valid Wasm binary builders ---

type stubWorkspaceAdapter struct {
	settled      bool
	settledClean bool
}

func (s *stubWorkspaceAdapter) Open(context.Context, OpenRequest) (GuestFile, Errno) {
	return nil, ErrnoENOENT
}
func (s *stubWorkspaceAdapter) Stat(context.Context, string) (StatInfo, Errno) {
	return StatInfo{}, ErrnoENOENT
}
func (s *stubWorkspaceAdapter) Lstat(context.Context, string) (StatInfo, Errno) {
	return StatInfo{}, ErrnoENOENT
}
func (s *stubWorkspaceAdapter) ReadDir(context.Context, string) ([]DirEntry, Errno) {
	return nil, ErrnoENOENT
}
func (s *stubWorkspaceAdapter) Mkdir(context.Context, string, fs.FileMode) Errno { return ErrnoEROFS }
func (s *stubWorkspaceAdapter) Unlink(context.Context, string) Errno             { return ErrnoEROFS }
func (s *stubWorkspaceAdapter) Rmdir(context.Context, string) Errno              { return ErrnoEROFS }
func (s *stubWorkspaceAdapter) Rename(context.Context, string, string) Errno     { return ErrnoEXDEV }
func (s *stubWorkspaceAdapter) Readlink(context.Context, string) (string, Errno) {
	return "", ErrnoEINVAL
}
func (s *stubWorkspaceAdapter) Settle(_ context.Context, clean bool) (*SettlementReport, error) {
	s.settled = true
	s.settledClean = clean
	return &SettlementReport{CleanCompletion: clean}, nil
}

func wasmSection(id byte, payload []byte) []byte {
	out := []byte{id}
	out = append(out, encodeULEB128(uint32(len(payload)))...)
	return append(out, payload...)
}

func encodeULEB128(v uint32) []byte {
	var out []byte
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			b |= 0x80
		}
		out = append(out, b)
		if v == 0 {
			return out
		}
	}
}

func wasmString(s string) []byte {
	out := encodeULEB128(uint32(len(s)))
	return append(out, []byte(s)...)
}

func wasmModuleWithImport(modName, fnName string) []byte {
	mod := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	// Type 0: () -> ()
	mod = append(mod, wasmSection(1, []byte{0x01, 0x60, 0x00, 0x00})...)
	// Import 0: modName.fnName func type 0
	imp := []byte{0x01}
	imp = append(imp, wasmString(modName)...)
	imp = append(imp, wasmString(fnName)...)
	imp = append(imp, 0x00, 0x00)
	mod = append(mod, wasmSection(2, imp)...)
	return mod
}

func wasmFreshCounterModule() []byte {
	mod := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	// Type section: type 0 = (i32)->(), type 1 = ()->()
	mod = append(mod, wasmSection(1, []byte{
		0x02,
		0x60, 0x01, 0x7f, 0x00,
		0x60, 0x00, 0x00,
	})...)
	// Import section: wasi_snapshot_preview1.proc_exit (func idx 0, type 0)
	imp := []byte{0x01}
	imp = append(imp, wasmString("wasi_snapshot_preview1")...)
	imp = append(imp, wasmString("proc_exit")...)
	imp = append(imp, 0x00, 0x00)
	mod = append(mod, wasmSection(2, imp)...)
	// Function section: func idx 1 uses type 1
	mod = append(mod, wasmSection(3, []byte{0x01, 0x01})...)
	// Memory section: 1 memory, min 1 page
	mod = append(mod, wasmSection(5, []byte{0x01, 0x00, 0x01})...)
	// Global section: 1 mutable i32 = 0
	mod = append(mod, wasmSection(6, []byte{0x01, 0x7f, 0x01, 0x41, 0x00, 0x0b})...)
	// Export section: "memory" (mem 0), "_start" (func 1)
	exp := []byte{0x02}
	exp = append(exp, wasmString("memory")...)
	exp = append(exp, 0x02, 0x00)
	exp = append(exp, wasmString("_start")...)
	exp = append(exp, 0x00, 0x01)
	mod = append(mod, wasmSection(7, exp)...)
	// Code section: increment global 0, call proc_exit(global0 - 1)
	body := []byte{
		0x00,       // 0 locals
		0x23, 0x00, // global.get 0
		0x41, 0x01, // i32.const 1
		0x6a,       // i32.add
		0x24, 0x00, // global.set 0
		0x23, 0x00, // global.get 0
		0x41, 0x01, // i32.const 1
		0x6b,       // i32.sub
		0x10, 0x00, // call 0 (proc_exit)
		0x0b, // end
	}
	code := []byte{0x01}
	code = append(code, encodeULEB128(uint32(len(body)))...)
	code = append(code, body...)
	mod = append(mod, wasmSection(10, code)...)
	return mod
}

func wasmInfiniteLoopModule() []byte {
	mod := []byte{0x00, 0x61, 0x73, 0x6d, 0x01, 0x00, 0x00, 0x00}
	mod = append(mod, wasmSection(1, []byte{0x01, 0x60, 0x00, 0x00})...)
	mod = append(mod, wasmSection(3, []byte{0x01, 0x00})...)
	mod = append(mod, wasmSection(5, []byte{0x01, 0x00, 0x01})...)
	exp := []byte{0x02}
	exp = append(exp, wasmString("memory")...)
	exp = append(exp, 0x02, 0x00)
	exp = append(exp, wasmString("_start")...)
	exp = append(exp, 0x00, 0x00)
	mod = append(mod, wasmSection(7, exp)...)
	body := []byte{
		0x00,       // 0 locals
		0x03, 0x40, // loop (void)
		0x0c, 0x00, // br 0
		0x0b, // end loop
		0x0b, // end func
	}
	code := []byte{0x01}
	code = append(code, encodeULEB128(uint32(len(body)))...)
	code = append(code, body...)
	mod = append(mod, wasmSection(10, code)...)
	return mod
}

func TestWASIImportAuthority(t *testing.T) {
	policy := DefaultWASIImportPolicy()
	if len(policy) == 0 {
		t.Fatal("missing WASI policy")
	}
	for _, spec := range policy {
		for _, other := range []WasmImportSpec{
			{Module: "env", Name: spec.Name, Kind: spec.Kind},
			{Module: spec.Module, Name: spec.Name, Kind: "memory"},
			{Module: spec.Module, Name: spec.Name + "_unknown", Kind: spec.Kind},
		} {
			report := AuditObservedImports([]WasmImportSpec{other}, policy)
			if report.Passed || len(report.Undeclared) != 1 || report.Observed[0].Authority != "none" {
				t.Fatalf("changed import identity received authority: %+v", report)
			}
		}
	}

	var groups [][]string
	testutil.FailErr(t, "read policy", json.Unmarshal([]byte(wasiImports), &groups))
	for i, group := range groups {
		for _, replacement := range [][][]string{
			nil, {group, group}, {group[:1]}, {nil},
			{append(slices.Clone(group), group[1])},
			{append(slices.Clone(group), groups[(i+1)%len(groups)][1])},
			{append(slices.Clone(group), "bad name")},
			{append([]string{"unknown"}, group[1:]...)},
		} {
			data, err := json.Marshal(slices.Concat(groups[:i], replacement, groups[i+1:]))
			testutil.FailErr(t, "marshal policy", err)
			if specs, err := parseWASIImports(string(data)); err == nil || len(specs) != 0 {
				t.Fatalf("broken policy granted authority replacing %s with %v: %+v", group[0], replacement, specs)
			}
		}
	}
}
