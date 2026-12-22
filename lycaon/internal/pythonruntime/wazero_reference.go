//go:build !paintedwolf_release

package pythonruntime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
	experimentalsysfs "github.com/tetratelabs/wazero/experimental/sysfs"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
	"github.com/tetratelabs/wazero/sys"
)

func newReferenceRuntime(ctx context.Context, cfg RuntimeConfig) (Runtime, error) {
	return NewWazeroRuntime(ctx, cfg)
}

type procExitContextKey struct{}

type procExitTracker struct {
	called atomic.Bool
	code   atomic.Uint32
}

func newProcExitListenerFactory() experimental.FunctionListenerFactory {
	return experimental.FunctionListenerFactoryFunc(func(def api.FunctionDefinition) experimental.FunctionListener {
		if def.Name() != "proc_exit" {
			return nil
		}
		return experimental.FunctionListenerFunc(func(ctx context.Context, _ api.Module, _ api.FunctionDefinition, params []uint64, _ experimental.StackIterator) {
			if tr, ok := ctx.Value(procExitContextKey{}).(*procExitTracker); ok && tr != nil {
				tr.called.Store(true)
				if len(params) > 0 {
					tr.code.Store(wasiWord(params[0]))
				}
			}
		})
	})
}

type compiledVariant struct {
	compiling bool
	done      bool
	mod       wazero.CompiledModule
	err       error
}

// WazeroRuntime hosts an immutable compiled WASI module and instantiates a
// fresh guest per Execute call.
type WazeroRuntime struct {
	backend              BackendKind
	rt                   wazero.Runtime
	mu                   sync.Mutex
	cond                 *sync.Cond
	closed               bool
	closeDone            chan struct{}
	closeErr             error
	activeOps            int
	nextInterruptID      uint64
	activeInterrupts     map[uint64]func()
	wasmBytes            []byte
	unmetered            compiledVariant
	metered              compiledVariant
	prepareMeteredHook   func(context.Context)
	prepareUnmeteredHook func(context.Context)
	manifest             *ImageManifest
	imageDir             string
	scratchRoot          string
	workspaceMount       string
	useTrustedBootstrap  bool
	audit                *ImportAuditReport
	clock                Clock
	entropy              Entropy
	memLimitPgs          uint32
}

// NewWazeroRuntime validates cfg.WasmBytes, audits its actual Wasm imports,
// and prepares the reusable immutable runtime. Native compilation of the
// unmetered or fuel-metered variant is deferred until first execution of that
// mode so metered callers never pay memory or compile time for an unused copy.
func NewWazeroRuntime(ctx context.Context, cfg RuntimeConfig) (*WazeroRuntime, error) {
	if len(cfg.WasmBytes) == 0 {
		return nil, errors.New("wazero runtime requires non-empty WasmBytes")
	}

	backend, err := resolveWazeroBackend(cfg.Backend)
	if err != nil {
		return nil, err
	}
	// The memory limit is enforced by memoryLimitAllocator, not the runtime's
	// page cap: a capped grow fails before any host code can record the stop.
	if cfg.DefaultMemoryLimitPages > 0 {
		if err := checkStaticMemoryLimit(cfg.WasmBytes, cfg.DefaultMemoryLimitPages); err != nil {
			return nil, err
		}
	}

	policy := cfg.ImportPolicy
	if len(policy) == 0 && cfg.Manifest != nil && len(cfg.Manifest.WasmImports) > 0 {
		policy = cfg.Manifest.WasmImports
	}
	if len(policy) == 0 {
		policy = DefaultWASIImportPolicy()
	}
	audit, err := auditWasmBytes(cfg.WasmBytes, policy)
	if err != nil {
		return nil, err
	}
	if cfg.EnforceImportAudit && !audit.Passed {
		return nil, fmt.Errorf("%w: %d denied, %d undeclared", ErrImportAuditFailed, len(audit.Denied), len(audit.Undeclared))
	}

	rtCfg := wazero.NewRuntimeConfigCompiler()
	if backend == BackendWazeroInterpreter {
		rtCfg = wazero.NewRuntimeConfigInterpreter()
	}
	rtCfg = rtCfg.WithCloseOnContextDone(true).WithDebugInfoEnabled(false)
	rt := wazero.NewRuntimeWithConfig(ctx, rtCfg)
	wasiCtx := experimental.WithFunctionListenerFactory(ctx, newProcExitListenerFactory())
	if _, err := wasi_snapshot_preview1.Instantiate(wasiCtx, rt); err != nil {
		_ = rt.Close(ctx)
		return nil, fmt.Errorf("instantiate wasi_snapshot_preview1: %w", err)
	}

	clk := cfg.Clock
	if clk == nil {
		clk = NewSystemClock()
	}
	ent := cfg.Entropy
	if ent == nil {
		ent = CryptoEntropy{}
	}
	wsMount := cfg.WorkspaceMount
	if strings.TrimSpace(wsMount) == "" {
		wsMount = DefaultGuestWorkspaceMount
	}
	if strings.TrimSpace(cfg.ScratchRoot) != "" {
		if err := os.MkdirAll(cfg.ScratchRoot, 0o700); err != nil {
			_ = rt.Close(ctx)
			return nil, fmt.Errorf("create scratch root: %w", err)
		}
		// Sweep any orphaned per-invocation scratch directories left behind by
		// a previously crashed or abruptly terminated host process.
		_, _ = CleanOrphanedScratchDirs(cfg.ScratchRoot)
	}

	wr := &WazeroRuntime{
		backend:             backend,
		rt:                  rt,
		closeDone:           make(chan struct{}),
		activeInterrupts:    make(map[uint64]func()),
		wasmBytes:           append([]byte(nil), cfg.WasmBytes...),
		manifest:            cfg.Manifest,
		imageDir:            cfg.ImageDir,
		scratchRoot:         cfg.ScratchRoot,
		workspaceMount:      wsMount,
		useTrustedBootstrap: cfg.UseTrustedBootstrap,
		audit:               audit,
		clock:               clk,
		entropy:             ent,
		memLimitPgs:         cfg.DefaultMemoryLimitPages,
	}
	wr.cond = sync.NewCond(&wr.mu)
	return wr, nil
}

func auditWasmBytes(wasmBytes []byte, policy []WasmImportSpec) (*ImportAuditReport, error) {
	observed, err := parseWasmFuncImports(wasmBytes)
	if err != nil {
		return nil, err
	}
	return AuditObservedImports(observed, policy), nil
}

func (r *WazeroRuntime) releaseOp() {
	r.mu.Lock()
	r.activeOps--
	if r.activeOps == 0 && r.closed {
		r.cond.Broadcast()
	}
	r.mu.Unlock()
}

// prepareModule acquires an active-operation lease and prepares the selected
// compiled variant (metered or unmetered) outside any per-invocation timeout.
// Already-cancelled callers skip compilation and return (nil, noop, nil) so
// Execute can preserve the cancelled outcome while allowing a later live caller
// to compile.
func (r *WazeroRuntime) prepareModule(ctx context.Context, metered bool) (wazero.CompiledModule, func(), error) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil, nil, ErrRuntimeClosed
	}
	select {
	case <-ctx.Done():
		r.mu.Unlock()
		return nil, func() {}, nil
	default:
	}
	v := &r.unmetered
	if metered {
		v = &r.metered
	}
	for {
		if r.closed {
			r.mu.Unlock()
			return nil, nil, ErrRuntimeClosed
		}
		if v.done {
			if v.err != nil {
				err := v.err
				r.mu.Unlock()
				return nil, nil, wrapCompileErr(metered, err)
			}
			mod := v.mod
			r.activeOps++
			r.mu.Unlock()
			return mod, r.releaseOp, nil
		}
		if !v.compiling {
			v.compiling = true
			r.activeOps++
			wasmBytes := r.wasmBytes
			hook := r.prepareUnmeteredHook
			if metered {
				hook = r.prepareMeteredHook
			}
			r.mu.Unlock()

			mod, compileErr := r.compileVariant(ctx, wasmBytes, metered, hook)

			r.mu.Lock()
			v.mod = mod
			v.err = compileErr
			v.done = true
			v.compiling = false
			r.cond.Broadcast()
			if r.closed {
				r.activeOps--
				if r.activeOps == 0 {
					r.cond.Broadcast()
				}
				r.mu.Unlock()
				return nil, nil, ErrRuntimeClosed
			}
			if compileErr != nil {
				r.activeOps--
				r.mu.Unlock()
				return nil, nil, wrapCompileErr(metered, compileErr)
			}
			r.mu.Unlock()
			return mod, r.releaseOp, nil
		}
		r.cond.Wait()
	}
}

func (r *WazeroRuntime) compileVariant(
	ctx context.Context,
	wasmBytes []byte,
	metered bool,
	hook func(context.Context),
) (wazero.CompiledModule, error) {
	if hook != nil {
		hook(ctx)
	}
	src := wasmBytes
	if metered {
		instrumented, err := InstrumentWasmFuel(wasmBytes)
		if err != nil {
			return nil, err
		}
		src = instrumented
	}
	return r.rt.CompileModule(context.WithoutCancel(ctx), src)
}

func wrapCompileErr(metered bool, err error) error {
	if metered {
		return fmt.Errorf("compile metered wasm module: %w", err)
	}
	return fmt.Errorf("compile wasm module: %w", err)
}

// Info reports the actual instantiated wazero backend kind.
func (r *WazeroRuntime) Info() RuntimeInfo {
	return RuntimeInfo{Backend: r.backend}
}

// Manifest returns the image manifest associated with this runtime.
func (r *WazeroRuntime) Manifest() *ImageManifest { return r.manifest }

// ImportAudit returns the compiled module's import audit report.
func (r *WazeroRuntime) ImportAudit() *ImportAuditReport { return r.audit }

func (r *WazeroRuntime) registerInterrupt(fn func()) uint64 {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		fn()
		return 0
	}
	r.nextInterruptID++
	id := r.nextInterruptID
	r.activeInterrupts[id] = fn
	r.mu.Unlock()
	return id
}

func (r *WazeroRuntime) unregisterInterrupt(id uint64) {
	if id == 0 {
		return
	}
	r.mu.Lock()
	delete(r.activeInterrupts, id)
	r.mu.Unlock()
}

// Close initiates runtime shutdown once, interrupts any in-flight executions,
// rejects new work, and waits for cleanup to finish or ctx to be canceled.
// Safe for concurrent and repeated calls.
func (r *WazeroRuntime) Close(ctx context.Context) error {
	var interrupts []func()
	r.mu.Lock()
	if !r.closed {
		r.closed = true
		if len(r.activeInterrupts) > 0 {
			interrupts = make([]func(), 0, len(r.activeInterrupts))
			for id, fn := range r.activeInterrupts {
				interrupts = append(interrupts, fn)
				delete(r.activeInterrupts, id)
			}
		}
		r.cond.Broadcast()
		go r.finishClose(context.WithoutCancel(ctx))
	}
	r.mu.Unlock()

	for _, fn := range interrupts {
		fn()
	}

	select {
	case <-r.closeDone:
		return r.closeErr
	default:
	}
	select {
	case <-r.closeDone:
		return r.closeErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *WazeroRuntime) finishClose(closeCtx context.Context) {
	r.mu.Lock()
	for r.activeOps > 0 {
		r.cond.Wait()
	}
	rt := r.rt
	r.mu.Unlock()

	err := rt.Close(closeCtx)

	r.mu.Lock()
	r.unmetered.mod = nil
	r.metered.mod = nil
	r.wasmBytes = nil
	r.closeErr = err
	r.mu.Unlock()
	close(r.closeDone)
}

// Execute instantiates a fresh guest module for inv, enforces configured
// output/time/memory/work boundaries, settles the workspace adapter, and
// releases all guest resources before returning.
func (r *WazeroRuntime) Execute(ctx context.Context, inv Invocation) (*ExecutionResult, error) {
	targetMod, release, prepErr := r.prepareModule(ctx, inv.Limits.MaxGuestWork > 0)
	if prepErr != nil {
		return nil, prepErr
	}
	defer release()

	start := r.clock.Now()
	execCtx, cancel := context.WithCancel(ctx)
	if inv.Limits.Timeout > 0 {
		execCtx, cancel = context.WithTimeout(ctx, inv.Limits.Timeout)
	}
	defer cancel()

	latch := NewStopLatch(cancel)
	latch.now = r.clock.Now
	interruptID := r.registerInterrupt(func() {
		latch.Trigger(TerminalStop{
			Code:   StopCancelled,
			Reason: "runtime closed",
		})
	})
	defer r.unregisterInterrupt(interruptID)
	if inv.StopLatch != nil {
		inv.StopLatch.RegisterSealer(func() {
			if stop := inv.StopLatch.Stop(); stop != nil {
				latch.Trigger(*stop)
			}
		})
		latch.RegisterSealer(func() {
			if stop := latch.Stop(); stop != nil {
				inv.StopLatch.Trigger(*stop)
			}
		})
	}
	meter := NewWorkMeter(inv.Limits.MaxGuestWork, inv.Limits.MaxHostWork, inv.Limits.MaxStagedBytes, latch)
	procExit := &procExitTracker{}
	execCtx = context.WithValue(execCtx, procExitContextKey{}, procExit)
	if r.memLimitPgs > 0 {
		execCtx = experimental.WithMemoryAllocator(execCtx, memoryLimitAllocator{
			limitBytes: uint64(r.memLimitPgs) * wasmPageBytes,
			latch:      latch,
		})
	}

	var (
		argv []string
		err  error
	)
	if r.useTrustedBootstrap {
		cwd := normalizeGuestCWD(r.workspaceMount, inv.CWD)
		argv, err = BuildBootstrapArgv(BootstrapConfig{
			Mode:           inv.Mode,
			Code:           inv.Code,
			Script:         inv.Script,
			Module:         inv.Module,
			CLI:            inv.CLI,
			ConsoleEntry:   inv.ConsoleEntry,
			CWD:            cwd,
			Args:           inv.Args,
			PackagesMount:  DefaultGuestPackagesMount,
			ScratchMount:   DefaultGuestScratchMount,
			HTTPBridgePath: inv.HTTPBridgePath,
		})
	} else {
		argv, err = BuildArgv(inv)
	}
	if err != nil {
		return nil, err
	}

	// Create a fresh program-private scratch directory per invocation and clean
	// it up deterministically after the guest module closes.
	invScratch, err := os.MkdirTemp(r.scratchRoot, "pw-py-scratch-*")
	if err != nil {
		return nil, fmt.Errorf("create per-invocation scratch dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(invScratch) }() // #nosec G703 -- invScratch is created by os.MkdirTemp under host-owned scratchRoot.

	var stderrCapture bytes.Buffer
	stderrTarget := io.Writer(&stderrCapture)
	if inv.Stderr != nil {
		stderrTarget = io.MultiWriter(inv.Stderr, &stderrCapture)
	}
	sealedStdout := NewSealedWriter(inv.Stdout, latch, inv.Limits.MaxOutputBytes)
	sealedStderr := NewSealedWriter(stderrTarget, latch, inv.Limits.MaxOutputBytes)

	modCfg, wsFS := r.buildModuleConfig(execCtx, inv, argv, sealedStdout, sealedStderr, latch, meter, invScratch)

	var (
		mod       api.Module
		runErr    error
		peakPages uint32
	)
	if inv.Limits.MaxGuestWork > 0 {
		mod, runErr = r.executeMeteredModule(execCtx, targetMod, modCfg, inv.Limits.MaxGuestWork, meter, latch)
	} else if targetMod == nil {
		runErr = execCtx.Err()
	} else {
		mod, runErr = r.rt.InstantiateModule(execCtx, targetMod, modCfg)
	}

	var unclosedWriteDescs int64
	if wsFS != nil {
		unclosedWriteDescs = wsFS.OpenWriteDescriptors()
	}

	if mod != nil {
		if mem := mod.Memory(); mem != nil {
			peakPages = mem.Size() / wasmPageBytes
		}
		_ = mod.Close(context.WithoutCancel(execCtx))
	}

	res := &ExecutionResult{
		ExecutionID: inv.ExecutionID,
		Backend:     r.Info().Backend,
		GuestStderr: stderrCapture.String(),
		Usage: ResourceUsage{
			GuestWork:       meter.GuestWork(),
			HostWork:        meter.HostWork(),
			PeakMemoryPages: peakPages,
			StdoutBytes:     sealedStdout.WrittenBytes(),
			StderrBytes:     sealedStderr.WrittenBytes(),
			StagedBytes:     meter.StagedBytes(),
			Duration:        r.clock.Now().Sub(start),
		},
	}

	r.classifyOutcome(execCtx, latch, runErr, res)

	// Host-confirmed clean finalization requirements:
	// 1. In trusted bootstrap mode, _start must return cleanly without proc_exit (rejecting os._exit(0)).
	// 2. Zero stdout/stderr write or flush errors.
	// 3. Zero unclosed host-tracked workspace write descriptors.
	if r.useTrustedBootstrap && procExit.called.Load() {
		res.CleanCompletion = false
		res.Diagnostics = append(res.Diagnostics, fmt.Sprintf("abrupt guest exit via proc_exit(%d) bypassed clean finalization", procExit.code.Load()))
	}
	if sealedStdout.HadError() || sealedStderr.HadError() {
		res.CleanCompletion = false
		res.Diagnostics = append(res.Diagnostics, "guest output stream reported write or seal error")
	}
	if unclosedWriteDescs > 0 {
		res.CleanCompletion = false
		res.Diagnostics = append(res.Diagnostics, fmt.Sprintf("guest exited with %d unclosed workspace write descriptor(s)", unclosedWriteDescs))
	}

	settlePythonWorkspace(execCtx, inv.Workspace, res, latch)

	return res, nil
}

func wasiClockResolution(nanos int64) sys.ClockResolution {
	return sys.ClockResolution(min(max(1, nanos), math.MaxUint32)) // #nosec G115 -- Clamp to the supported ABI range.
}

func (r *WazeroRuntime) executeMeteredModule(
	execCtx context.Context,
	targetMod wazero.CompiledModule,
	modCfg wazero.ModuleConfig,
	maxGuestWork uint64,
	meter *WorkMeter,
	latch *StopLatch,
) (api.Module, error) {
	if targetMod == nil {
		return nil, execCtx.Err()
	}
	// Instantiate without auto-running _start so we can seed __pw_fuel first.
	mod, runErr := r.rt.InstantiateModule(execCtx, targetMod, modCfg.WithStartFunctions())
	if runErr != nil || mod == nil {
		return mod, runErr
	}
	if g := mod.ExportedGlobal(FuelGlobalExportName); g != nil {
		if mg, ok := g.(api.MutableGlobal); ok {
			mg.Set(maxGuestWork)
		}
	}
	if startFn := mod.ExportedFunction("_start"); startFn != nil {
		_, runErr = startFn.Call(execCtx)
	}
	if g := mod.ExportedGlobal(FuelGlobalExportName); g != nil {
		rem := signedWASI64(g.Get())
		if rem < 0 {
			fuelUsed := maxGuestWork
			if fuelUsed < math.MaxUint64 {
				fuelUsed++
			}
			meter.SetGuestWork(fuelUsed)
			latch.Trigger(TerminalStop{
				Code:   StopWorkLimitExceeded,
				Reason: fmt.Sprintf("guest work fuel exhausted (limit %d)", maxGuestWork),
			})
		} else if uint64(rem) <= maxGuestWork {
			meter.SetGuestWork(maxGuestWork - uint64(rem))
		}
	}
	return mod, runErr
}

func (r *WazeroRuntime) buildModuleConfig(
	execCtx context.Context,
	inv Invocation,
	argv []string,
	stdout, stderr io.Writer,
	latch *StopLatch,
	meter *WorkMeter,
	invScratch string,
) (wazero.ModuleConfig, *WorkspaceSysFS) {
	cfg := wazero.NewModuleConfig().
		WithName("").
		WithArgs(argv...).
		WithStdout(stdout).
		WithStderr(stderr).
		WithRandSource(r.entropy.Reader()).
		WithWalltime(func() (sec int64, nsec int32) {
			now := r.clock.Now()
			return now.Unix(), int32(now.Nanosecond()) // #nosec G115 -- A time.Time nanosecond field is always below 1e9.
		}, wasiClockResolution(r.clock.WallResolutionNanos())).
		WithNanotime(func() int64 {
			return r.clock.MonotonicNanos()
		}, wasiClockResolution(r.clock.MonotonicResolutionNanos())).
		WithNanosleep(func(ns int64) { waitGuestSleep(execCtx, latch, time.Duration(ns)) })

	if inv.Stdin != nil {
		cfg = cfg.WithStdin(inv.Stdin)
	}
	for k, v := range inv.Env {
		cfg = cfg.WithEnv(k, v)
	}

	fsCfg := wazero.NewFSConfig()
	if sysCfg, ok := fsCfg.(experimentalsysfs.FSConfig); ok {
		fsCfg = sysCfg.WithSysFSMount(NullDeviceFS{}, "/dev")
	}
	if r.imageDir != "" && r.manifest != nil {
		if stdlibAbs, err := resolveInsideDir(r.imageDir, r.manifest.Interpreter.StdlibPath); err == nil {
			fsCfg = fsCfg.WithReadOnlyDirMount(stdlibAbs, "/usr/local/lib")
		}
		if r.manifest.PackagesRoot != "" {
			if pkgAbs, err := resolveInsideDir(r.imageDir, r.manifest.PackagesRoot); err == nil {
				fsCfg = fsCfg.WithReadOnlyDirMount(pkgAbs, DefaultGuestPackagesMount)
			}
		}
	}
	if invScratch != "" {
		fsCfg = fsCfg.WithDirMount(invScratch, DefaultGuestScratchMount)
	}
	var wsFS *WorkspaceSysFS
	if inv.Workspace != nil {
		wsFS = NewWorkspaceSysFS(WorkspaceSysFSConfig{
			Context:     execCtx,
			ExecutionID: inv.ExecutionID,
			Namespace:   NamespaceWorkspace,
			Adapter:     inv.Workspace,
			Observer:    inv.Observer,
			Latch:       latch,
			Meter:       meter,
		})
		if sysCfg, ok := fsCfg.(experimentalsysfs.FSConfig); ok {
			fsCfg = sysCfg.WithSysFSMount(wsFS, r.workspaceMount)
		}
	}
	if len(inv.ExtraSysMounts) > 0 {
		mounts := make([]string, 0, len(inv.ExtraSysMounts))
		for m := range inv.ExtraSysMounts {
			mounts = append(mounts, m)
		}
		sort.Strings(mounts)
		for _, m := range mounts {
			if fsys := inv.ExtraSysMounts[m]; fsys != nil {
				if sysCfg, ok := fsCfg.(experimentalsysfs.FSConfig); ok {
					fsCfg = sysCfg.WithSysFSMount(fsys, m)
				}
			}
		}
	}
	return cfg.WithFSConfig(fsCfg), wsFS
}

func (r *WazeroRuntime) classifyOutcome(execCtx context.Context, latch *StopLatch, runErr error, res *ExecutionResult) {
	if runErr == nil {
		if latch.Stopped() {
			res.Stop = latch.Stop()
			res.CleanCompletion = false
			return
		}
		res.ExitCode = 0
		res.CleanCompletion = true
		return
	}

	var exitErr *sys.ExitError
	if errors.As(runErr, &exitErr) {
		code := exitErr.ExitCode()
		if code == sys.ExitCodeDeadlineExceeded || code == sys.ExitCodeContextCanceled {
			latch.Trigger(TerminalStop{
				Code:   StopCancelled,
				Reason: runErr.Error(),
			})
			res.ExitCode = int(code)
			res.Stop = latch.Stop()
			res.CleanCompletion = false
			return
		}
		res.ExitCode = int(code)
		if code == 0 && !latch.Stopped() && execCtx.Err() == nil {
			res.CleanCompletion = true
			return
		}
		res.Stop = latch.Stop()
		res.CleanCompletion = false
		return
	}

	if errors.Is(runErr, context.Canceled) || errors.Is(runErr, context.DeadlineExceeded) || execCtx.Err() != nil {
		latch.Trigger(TerminalStop{
			Code:   StopCancelled,
			Reason: runErr.Error(),
		})
		res.ExitCode = 1
		res.Stop = latch.Stop()
		res.CleanCompletion = false
		return
	}

	res.ExitCode = 1
	res.Stop = latch.Stop()
	res.CleanCompletion = false
	res.Diagnostics = append(res.Diagnostics, runErr.Error())
}
