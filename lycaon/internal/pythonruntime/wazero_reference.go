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
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/policycode"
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

type wasiTimePathListener struct{}

func (wasiTimePathListener) Before(ctx context.Context, _ api.Module, _ api.FunctionDefinition, params []uint64, _ experimental.StackIterator) {
	if st := wasiTimeStateFromContext(ctx); st != nil && len(params) >= 7 {
		st.inPathSetTimes = true
		st.lookupFlags = api.DecodeU32(params[1])
		st.fstFlags = api.DecodeU32(params[6])
	}
}

func (wasiTimePathListener) After(ctx context.Context, _ api.Module, _ api.FunctionDefinition, _ []uint64) {
	if st := wasiTimeStateFromContext(ctx); st != nil {
		st.inPathSetTimes = false
		st.lookupFlags = 0
		st.fstFlags = 0
	}
}

func (wasiTimePathListener) Abort(ctx context.Context, _ api.Module, _ api.FunctionDefinition, _ error) {
	if st := wasiTimeStateFromContext(ctx); st != nil {
		st.inPathSetTimes = false
		st.lookupFlags = 0
		st.fstFlags = 0
	}
}

type wasiTimeFdListener struct{}

func (wasiTimeFdListener) Before(ctx context.Context, _ api.Module, _ api.FunctionDefinition, params []uint64, _ experimental.StackIterator) {
	if st := wasiTimeStateFromContext(ctx); st != nil && len(params) >= 4 {
		st.inFdSetTimes = true
		st.fstFlags = api.DecodeU32(params[3])
	}
}

func (wasiTimeFdListener) After(ctx context.Context, _ api.Module, _ api.FunctionDefinition, _ []uint64) {
	if st := wasiTimeStateFromContext(ctx); st != nil {
		st.inFdSetTimes = false
		st.fstFlags = 0
	}
}

func (wasiTimeFdListener) Abort(ctx context.Context, _ api.Module, _ api.FunctionDefinition, _ error) {
	if st := wasiTimeStateFromContext(ctx); st != nil {
		st.inFdSetTimes = false
		st.fstFlags = 0
	}
}

func newProcExitListenerFactory() experimental.FunctionListenerFactory {
	return experimental.FunctionListenerFactoryFunc(func(def api.FunctionDefinition) experimental.FunctionListener {
		switch def.Name() {
		case "proc_exit":
			return experimental.FunctionListenerFunc(func(ctx context.Context, _ api.Module, _ api.FunctionDefinition, params []uint64, _ experimental.StackIterator) {
				if tr, ok := ctx.Value(procExitContextKey{}).(*procExitTracker); ok && tr != nil {
					tr.called.Store(true)
					if len(params) > 0 {
						tr.code.Store(wasiWord(params[0]))
					}
				}
			})
		case "path_filestat_set_times":
			return wasiTimePathListener{}
		case "fd_filestat_set_times":
			return wasiTimeFdListener{}
		default:
			return nil
		}
	})
}

// WazeroRuntime caches each requested module variant and creates a fresh guest per execution.
type WazeroRuntime struct {
	backend             BackendKind
	rt                  wazero.Runtime
	wasmBytes           []byte
	compiled            wazero.CompiledModule
	compileSem          chan struct{}
	slotMu              sync.Mutex
	mu                  sync.Mutex
	drain               sync.WaitGroup
	active              map[*StopLatch]struct{}
	closing             chan struct{}
	closeDone           chan struct{}
	closeErr            error
	compiledMetered     wazero.CompiledModule
	imports             []WasmImportSpec
	extensionMount      string
	manifest            *ImageManifest
	imageDir            string
	scratchRoot         string
	workspaceMount      string
	useTrustedBootstrap bool
	audit               *ImportAuditReport
	clock               Clock
	entropy             Entropy
	memLimitPgs         uint32
}

// NewWazeroRuntime audits imports before compiling either execution variant.
func NewWazeroRuntime(ctx context.Context, cfg RuntimeConfig) (*WazeroRuntime, error) {
	if len(cfg.WasmBytes) == 0 {
		return nil, errors.New("wazero runtime requires non-empty WasmBytes")
	}

	backend, err := resolveWazeroBackend(cfg.Backend)
	if err != nil {
		return nil, err
	}
	rtCfg := wazero.NewRuntimeConfigCompiler()
	if backend == BackendWazeroInterpreter {
		rtCfg = wazero.NewRuntimeConfigInterpreter()
	}
	rtCfg = rtCfg.WithCloseOnContextDone(true).WithDebugInfoEnabled(false)
	// The memory limit is enforced by memoryLimitAllocator, not the runtime's
	// page cap: a capped grow fails before any host code can record the stop.
	if cfg.DefaultMemoryLimitPages > 0 {
		if err := checkStaticMemoryLimit(cfg.WasmBytes, cfg.DefaultMemoryLimitPages); err != nil {
			return nil, err
		}
	}
	rt := wazero.NewRuntimeWithConfig(ctx, rtCfg)
	wasiCtx := experimental.WithFunctionListenerFactory(ctx, newProcExitListenerFactory())
	if _, err := wasi_snapshot_preview1.Instantiate(wasiCtx, rt); err != nil {
		_ = rt.Close(ctx)
		return nil, fmt.Errorf("instantiate wasi_snapshot_preview1: %w", err)
	}

	imports, err := ParseWasmImportedFunctions(cfg.WasmBytes)
	if err != nil {
		_ = rt.Close(ctx)
		return nil, fmt.Errorf("read wasm imports: %w", err)
	}

	policy := cfg.ImportPolicy
	if len(policy) == 0 && cfg.Manifest != nil && len(cfg.Manifest.WasmImports) > 0 {
		policy = cfg.Manifest.WasmImports
	}
	if len(policy) == 0 {
		policy = DefaultWASIImportPolicy()
	}
	audit := AuditObservedImports(imports, policy)
	if cfg.EnforceImportAudit && !audit.Passed {
		_ = rt.Close(ctx)
		return nil, fmt.Errorf("%w: %d denied, %d undeclared", ErrImportAuditFailed, len(audit.Denied), len(audit.Undeclared))
	}

	clk := cfg.Clock
	if clk == nil {
		clk = NewSystemClock()
	}
	ent := cfg.Entropy
	if ent == nil {
		ent = CryptoEntropy{}
	}
	wsMount := strings.TrimSpace(cfg.WorkspaceMount)
	if strings.TrimSpace(cfg.ScratchRoot) != "" {
		if err := os.MkdirAll(cfg.ScratchRoot, 0o700); err != nil {
			_ = rt.Close(ctx)
			return nil, fmt.Errorf("create scratch root: %w", err)
		}
		// Sweep any orphaned per-invocation scratch directories left behind by
		// a previously crashed or abruptly terminated host process.
		_, _ = CleanOrphanedScratchDirs(cfg.ScratchRoot)
	}

	return &WazeroRuntime{
		active:              make(map[*StopLatch]struct{}),
		closing:             make(chan struct{}),
		closeDone:           make(chan struct{}),
		compileSem:          make(chan struct{}, 1),
		backend:             backend,
		rt:                  rt,
		wasmBytes:           append([]byte(nil), cfg.WasmBytes...),
		imports:             imports,
		extensionMount:      missingExtensionMount(cfg),
		manifest:            cfg.Manifest,
		imageDir:            cfg.ImageDir,
		scratchRoot:         cfg.ScratchRoot,
		workspaceMount:      wsMount,
		useTrustedBootstrap: cfg.UseTrustedBootstrap,
		audit:               audit,
		clock:               clk,
		entropy:             ent,
		memLimitPgs:         cfg.DefaultMemoryLimitPages,
	}, nil
}

func (r *WazeroRuntime) compiledSlot(metered bool) wazero.CompiledModule {
	r.slotMu.Lock()
	defer r.slotMu.Unlock()
	if metered {
		return r.compiledMetered
	}
	return r.compiled
}

func (r *WazeroRuntime) acquireCompile(ctx context.Context) (func(), error) {
	select {
	case <-r.closing:
		return nil, ErrRuntimeClosed
	default:
	}
	if ctx.Err() != nil {
		return nil, nil
	}
	select {
	case <-r.closing:
		return nil, ErrRuntimeClosed
	case <-ctx.Done():
		return nil, nil
	case r.compileSem <- struct{}{}:
		return func() { <-r.compileSem }, nil
	}
}

// Compile one variant at a time to bound peak memory.
func (r *WazeroRuntime) prepareModule(ctx context.Context, metered bool) (wazero.CompiledModule, error) {
	if cached := r.compiledSlot(metered); cached != nil {
		select {
		case <-r.closing:
			return nil, ErrRuntimeClosed
		default:
		}
		if ctx.Err() != nil {
			return nil, nil
		}
		return cached, nil
	}
	release, err := r.acquireCompile(ctx)
	if err != nil || release == nil {
		return nil, err
	}
	select {
	case <-r.closing:
		release()
		return nil, ErrRuntimeClosed
	default:
	}
	if ctx.Err() != nil {
		release()
		return nil, nil
	}
	if cached := r.compiledSlot(metered); cached != nil {
		release()
		return cached, nil
	}
	raw := r.wasmBytes
	if metered {
		instrumented, err := InstrumentWasmFuel(raw)
		if err != nil {
			release()
			return nil, err
		}
		raw = instrumented
	}
	if ctx.Err() != nil {
		release()
		return nil, nil
	}
	type compileResult struct {
		compiled wazero.CompiledModule
		err      error
	}
	compileDone := make(chan compileResult, 1)
	r.drain.Add(1)
	go func() {
		defer r.drain.Done()
		defer release()
		compiled, cerr := r.rt.CompileModule(ctx, raw)
		if cerr != nil {
			compileDone <- compileResult{err: cerr}
			return
		}
		if !slices.Equal(compiledImports(compiled), r.imports) {
			_ = compiled.Close(context.WithoutCancel(ctx))
			compileDone <- compileResult{err: errors.New("compiled wasm imports differ from audited module")}
			return
		}
		if ctx.Err() != nil {
			_ = compiled.Close(context.WithoutCancel(ctx))
			compileDone <- compileResult{err: ctx.Err()}
			return
		}
		select {
		case <-r.closing:
			_ = compiled.Close(context.WithoutCancel(ctx))
			compileDone <- compileResult{err: ErrRuntimeClosed}
			return
		default:
		}
		r.slotMu.Lock()
		if metered {
			r.compiledMetered = compiled
		} else {
			r.compiled = compiled
		}
		r.slotMu.Unlock()
		compileDone <- compileResult{compiled: compiled}
	}()
	select {
	case <-r.closing:
		return nil, ErrRuntimeClosed
	case <-ctx.Done():
		return nil, nil
	case res := <-compileDone:
		if res.err != nil {
			if errors.Is(res.err, ErrRuntimeClosed) {
				return nil, ErrRuntimeClosed
			}
			if ctx.Err() != nil && errors.Is(res.err, ctx.Err()) {
				return nil, nil
			}
			return nil, fmt.Errorf("compile wasm module: %w", res.err)
		}
		return res.compiled, nil
	}
}

// Prepare compiles and caches the shared module variant without guest time limits.
func (r *WazeroRuntime) Prepare(ctx context.Context, metered bool) error {
	if !r.admit() {
		return ErrRuntimeClosed
	}
	defer r.drain.Done()
	_, err := r.prepareModule(ctx, metered)
	return err
}

// Info reports the actual instantiated wazero backend kind.
func (r *WazeroRuntime) Info() RuntimeInfo {
	return RuntimeInfo{Backend: r.backend}
}

// Manifest returns the image manifest associated with this runtime.
func (r *WazeroRuntime) Manifest() *ImageManifest { return r.manifest }

// ImportAudit returns the verified image import policy report.
func (r *WazeroRuntime) ImportAudit() *ImportAuditReport { return r.audit }

// Execute instantiates a fresh guest module for inv, enforces configured
// output/time/memory/work boundaries, settles the workspace adapter, and
// releases all guest resources before returning.
func (r *WazeroRuntime) Execute(ctx context.Context, inv Invocation) (*ExecutionResult, error) {
	if !r.admit() {
		return nil, ErrRuntimeClosed
	}
	defer r.drain.Done()
	// Module preparation is shared across invocations and has no guest budget.
	var target wazero.CompiledModule
	if inv.StopLatch == nil || !inv.StopLatch.Stopped() {
		module, err := r.prepareModule(ctx, inv.Limits.MaxGuestWork > 0)
		if err != nil {
			return nil, err
		}
		target = module
	}
	start := r.clock.Now()
	var execCtx context.Context
	var cancel context.CancelFunc
	if inv.Limits.Timeout > 0 {
		execCtx, cancel = context.WithTimeout(ctx, inv.Limits.Timeout)
	} else {
		execCtx, cancel = context.WithCancel(ctx)
	}
	defer cancel()

	latch := NewStopLatch(cancel)
	latch.now = r.clock.Now
	if !r.register(latch) {
		return nil, ErrRuntimeClosed
	}
	defer r.unregister(latch)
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
	gate := resolveInvocationViewGate(r.useTrustedBootstrap, inv)
	outsideRecorder := NewOutsidePathRecorder(gate)
	accounting := NewExecutionAccounting()
	procExit := &procExitTracker{}
	execCtx = context.WithValue(execCtx, procExitContextKey{}, procExit)
	execCtx = context.WithValue(execCtx, wasiTimeCallKey{}, &wasiTimeCallState{})
	if r.memLimitPgs > 0 {
		execCtx = experimental.WithMemoryAllocator(execCtx, memoryLimitAllocator{
			limitBytes: uint64(r.memLimitPgs) * wasmPageBytes,
			latch:      latch,
		})
	}

	var (
		invScratch    string
		privateTempFS *ConfinedTempFS
		tempGuestPath = strings.TrimSpace(inv.TempGuestPath)
		err           error
	)
	if inv.TempHostFS == nil {
		lease, leaseErr := createLeasedScratchDir(r.scratchRoot, r.entropy)
		if leaseErr != nil {
			return nil, leaseErr
		}
		invScratch = lease.Dir()
		privateTempFS, err = NewConfinedTempFS(invScratch, false, nil)
		if err != nil {
			lease.Release()
			return nil, fmt.Errorf("open confined per-invocation scratch dir: %w", err)
		}
		defer func() {
			_ = privateTempFS.Close()
			lease.Release()
		}()
		if tempGuestPath == "" {
			tempGuestPath = filepath.ToSlash(invScratch)
		}
	}

	argv, err := buildExecutionArgv(r.useTrustedBootstrap, r.workspaceMount, tempGuestPath, inv)
	if err != nil {
		return nil, err
	}

	var stderrCapture bytes.Buffer
	stderrTarget := io.Writer(&stderrCapture)
	if inv.Stderr != nil {
		stderrTarget = io.MultiWriter(inv.Stderr, &stderrCapture)
	}
	sealedStdout := NewSealedWriter(inv.Stdout, latch, inv.Limits.MaxOutputBytes)
	sealedStderr := NewSealedWriter(stderrTarget, latch, inv.Limits.MaxOutputBytes)

	modCfg, err := r.buildModuleConfig(execCtx, inv, gate, outsideRecorder, accounting, argv, sealedStdout, sealedStderr, latch, meter, privateTempFS, tempGuestPath)
	if err != nil {
		return nil, err
	}

	var (
		mod       api.Module
		runErr    error
		peakPages uint32
	)
	if execCtx.Err() != nil {
		runErr = execCtx.Err()
	} else if target == nil {
		runErr = context.Canceled
	} else if inv.Limits.MaxGuestWork > 0 {
		mod, runErr = runMeteredWasmModule(execCtx, r.rt, target, modCfg, inv.Limits.MaxGuestWork, meter, latch)
	} else {
		mod, runErr = r.rt.InstantiateModule(execCtx, target, modCfg)
	}

	unclosedWriteDescs := accounting.OpenWriteDescriptors()

	if mod != nil {
		if mem := mod.Memory(); mem != nil {
			peakPages = mem.Size() / wasmPageBytes
		}
		_ = mod.Close(context.WithoutCancel(execCtx))
	}

	res := &ExecutionResult{
		ExecutionID:  inv.ExecutionID,
		Backend:      r.Info().Backend,
		OutsidePaths: outsideRecorder.Summary(),
		GuestStderr:  stderrCapture.String(),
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

func buildExecutionArgv(useTrustedBootstrap bool, workspaceMount, tempGuestPath string, inv Invocation) ([]string, error) {
	if !useTrustedBootstrap {
		return BuildArgv(inv)
	}
	cwd := resolveBootstrapCWD(workspaceMount, tempGuestPath, inv.CWD)
	return BuildBootstrapArgv(BootstrapConfig{
		Mode:           inv.Mode,
		Code:           inv.Code,
		Script:         inv.Script,
		Module:         inv.Module,
		CLI:            inv.CLI,
		ConsoleEntry:   inv.ConsoleEntry,
		CWD:            cwd,
		Args:           inv.Args,
		PackagesMount:  DefaultGuestPackagesMount,
		ScratchMount:   tempGuestPath,
		ActivatePath:   GuestActivatePath,
		HTTPBridgePath: inv.HTTPBridgePath,
		DatabaseNames:  inv.DatabaseNames,
	})
}

func runMeteredWasmModule(
	execCtx context.Context,
	rt wazero.Runtime,
	targetMod wazero.CompiledModule,
	modCfg wazero.ModuleConfig,
	maxGuestWork uint64,
	meter *WorkMeter,
	latch *StopLatch,
) (api.Module, error) {
	// Instantiate without auto-running _start so we can seed __pw_fuel first.
	mod, runErr := rt.InstantiateModule(execCtx, targetMod, modCfg.WithStartFunctions())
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
				Code:   policycode.PythonWorkLimitExceeded,
				Reason: fmt.Sprintf("guest work fuel exhausted (limit %d)", maxGuestWork),
			})
		} else if uint64(rem) <= maxGuestWork {
			meter.SetGuestWork(maxGuestWork - uint64(rem))
		}
	}
	return mod, runErr
}

func wasiClockResolution(nanos int64) sys.ClockResolution {
	return sys.ClockResolution(min(max(1, nanos), math.MaxUint32)) // #nosec G115 -- Clamp to the supported ABI range.
}

func (r *WazeroRuntime) buildModuleConfig(
	execCtx context.Context,
	inv Invocation,
	gate *ViewGate,
	outsideRecorder *OutsidePathRecorder,
	accounting *ExecutionAccounting,
	argv []string,
	stdout, stderr io.Writer,
	latch *StopLatch,
	meter *WorkMeter,
	privateTempFS *ConfinedTempFS,
	tempGuestPath string,
) (wazero.ModuleConfig, error) {
	docMounts, err := buildDocumentSysMounts(execCtx, inv, r.workspaceMount, gate, accounting, latch, meter)
	if err != nil {
		return nil, err
	}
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
	var refusingRoot *refusingRootFS
	var activeMounts []string
	if sysCfg, ok := fsCfg.(experimentalsysfs.FSConfig); ok {
		if !hasSlashMount(docMounts, inv.ExtraSysMounts) {
			refusingRoot = newRefusingRootFS(outsideRecorder)
			fsCfg = sysCfg.WithSysFSMount(refusingRoot, "/")
		}
	}
	if sysCfg, ok := fsCfg.(experimentalsysfs.FSConfig); ok {
		fsCfg = sysCfg.WithSysFSMount(NullDeviceFS{}, "/dev")
		activeMounts = append(activeMounts, "/dev")
	}
	if r.imageDir != "" && r.manifest != nil {
		if stdlibAbs, err := resolveInsideDir(r.imageDir, r.manifest.Interpreter.StdlibPath); err == nil {
			fsCfg = fsCfg.WithReadOnlyDirMount(stdlibAbs, stdlibMount)
			if sysCfg, ok := fsCfg.(experimentalsysfs.FSConfig); ok && r.extensionMount != "" {
				fsCfg = sysCfg.WithSysFSMount(extensionDirectory(), r.extensionMount)
			}
			activeMounts = append(activeMounts, stdlibMount)
			if r.extensionMount != "" {
				activeMounts = append(activeMounts, r.extensionMount)
			}
		}
		if r.manifest.PackagesRoot != "" {
			if pkgAbs, err := resolveInsideDir(r.imageDir, r.manifest.PackagesRoot); err == nil {
				fsCfg = fsCfg.WithReadOnlyDirMount(pkgAbs, DefaultGuestPackagesMount)
				activeMounts = append(activeMounts, DefaultGuestPackagesMount)
			}
		}
	}
	if inv.TempHostFS != nil && tempGuestPath != "" {
		if sysCfg, ok := fsCfg.(experimentalsysfs.FSConfig); ok {
			fsCfg = sysCfg.WithSysFSMount(inv.TempHostFS, tempGuestPath)
			activeMounts = append(activeMounts, tempGuestPath)
		}
	} else if privateTempFS != nil && tempGuestPath != "" {
		if sysCfg, ok := fsCfg.(experimentalsysfs.FSConfig); ok {
			fsCfg = sysCfg.WithSysFSMount(privateTempFS, tempGuestPath)
			activeMounts = append(activeMounts, tempGuestPath)
		}
	}
	for _, dm := range docMounts {
		if sysCfg, ok := fsCfg.(experimentalsysfs.FSConfig); ok {
			fsCfg = sysCfg.WithSysFSMount(dm.fs, dm.guestPath)
			activeMounts = append(activeMounts, dm.guestPath)
		}
	}
	httpBridgeFS := inv.ExtraSysMounts[GuestControlBridgeMount]
	if gate != nil || httpBridgeFS != nil {
		if sysCfg, ok := fsCfg.(experimentalsysfs.FSConfig); ok {
			fsCfg = sysCfg.WithSysFSMount(newControlBridgeFS(gate, httpBridgeFS, latch), GuestControlBridgeMount)
			activeMounts = append(activeMounts, GuestControlBridgeMount)
		}
	}
	if len(inv.ExtraSysMounts) > 0 {
		mounts := make([]string, 0, len(inv.ExtraSysMounts))
		for m := range inv.ExtraSysMounts {
			if m == GuestControlBridgeMount {
				continue
			}
			mounts = append(mounts, m)
		}
		sort.Strings(mounts)
		for _, m := range mounts {
			if fsys := inv.ExtraSysMounts[m]; fsys != nil {
				if sysCfg, ok := fsCfg.(experimentalsysfs.FSConfig); ok {
					fsCfg = sysCfg.WithSysFSMount(fsys, m)
					activeMounts = append(activeMounts, m)
				}
			}
		}
	}
	if refusingRoot != nil {
		refusingRoot.setActiveMounts(activeMounts)
	}
	return cfg.WithFSConfig(fsCfg), nil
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
				Code:   policycode.PythonCancelled,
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
			Code:   policycode.PythonCancelled,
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

func compiledImports(compiled wazero.CompiledModule) []WasmImportSpec {
	imports := compiled.ImportedFunctions()
	observed := make([]WasmImportSpec, 0, len(imports))
	for _, fn := range imports {
		modName, fnName, ok := fn.Import()
		if !ok {
			continue
		}
		observed = append(observed, WasmImportSpec{Module: modName, Name: fnName, Kind: "func"})
	}
	sortImportSpecs(observed)
	return observed
}
