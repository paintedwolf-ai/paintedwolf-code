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

// WazeroRuntime hosts an immutable compiled WASI module and instantiates a
// fresh guest per Execute call.
type WazeroRuntime struct {
	backend             BackendKind
	rt                  wazero.Runtime
	wasmBytes           []byte
	compiled            wazero.CompiledModule
	meteredOnce         sync.Once
	compiledMetered     wazero.CompiledModule
	compiledMeteredErr  error
	manifest            *ImageManifest
	imageDir            string
	scratchRoot         string
	workspaceMount      string
	useTrustedBootstrap bool
	audit               *ImportAuditReport
	clock               Clock
	entropy             Entropy
	parked              *ParkedGuestTracker
	memLimitPgs         uint32
}

// NewWazeroRuntime compiles cfg.WasmBytes once, audits its actual Wasm imports,
// and prepares the reusable immutable runtime.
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
	rtCfg = rtCfg.WithCloseOnContextDone(true)
	if cfg.DefaultMemoryLimitPages > 0 {
		rtCfg = rtCfg.WithMemoryLimitPages(cfg.DefaultMemoryLimitPages)
	}
	rt := wazero.NewRuntimeWithConfig(ctx, rtCfg)
	wasiCtx := experimental.WithFunctionListenerFactory(ctx, newProcExitListenerFactory())
	if _, err := wasi_snapshot_preview1.Instantiate(wasiCtx, rt); err != nil {
		_ = rt.Close(ctx)
		return nil, fmt.Errorf("instantiate wasi_snapshot_preview1: %w", err)
	}

	compiled, err := rt.CompileModule(ctx, cfg.WasmBytes)
	if err != nil {
		_ = rt.Close(ctx)
		return nil, fmt.Errorf("compile wasm module: %w", err)
	}

	policy := cfg.ImportPolicy
	if len(policy) == 0 && cfg.Manifest != nil && len(cfg.Manifest.WasmImports) > 0 {
		policy = cfg.Manifest.WasmImports
	}
	if len(policy) == 0 {
		policy = DefaultWASIImportPolicy()
	}
	audit := AuditCompiledModule(compiled, policy)
	if cfg.EnforceImportAudit && !audit.Passed {
		_ = rt.Close(ctx)
		return nil, fmt.Errorf("wasm import audit failed: %d denied, %d undeclared", len(audit.Denied), len(audit.Undeclared))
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

	return &WazeroRuntime{
		backend:             backend,
		rt:                  rt,
		wasmBytes:           append([]byte(nil), cfg.WasmBytes...),
		compiled:            compiled,
		manifest:            cfg.Manifest,
		imageDir:            cfg.ImageDir,
		scratchRoot:         cfg.ScratchRoot,
		workspaceMount:      wsMount,
		useTrustedBootstrap: cfg.UseTrustedBootstrap,
		audit:               audit,
		clock:               clk,
		entropy:             ent,
		parked:              NewParkedGuestTracker(cfg.ParkedBudget),
		memLimitPgs:         cfg.DefaultMemoryLimitPages,
	}, nil
}

func (r *WazeroRuntime) meteredModule(ctx context.Context) (wazero.CompiledModule, error) {
	r.meteredOnce.Do(func() {
		instrumented, err := InstrumentWasmFuel(r.wasmBytes)
		if err != nil {
			r.compiledMeteredErr = err
			return
		}
		r.compiledMetered, r.compiledMeteredErr = r.rt.CompileModule(context.WithoutCancel(ctx), instrumented)
	})
	return r.compiledMetered, r.compiledMeteredErr
}

// Info reports the actual instantiated wazero backend kind.
func (r *WazeroRuntime) Info() RuntimeInfo {
	return RuntimeInfo{Backend: r.backend}
}

// Manifest returns the image manifest associated with this runtime.
func (r *WazeroRuntime) Manifest() *ImageManifest { return r.manifest }

// ImportAudit returns the compiled module's import audit report.
func (r *WazeroRuntime) ImportAudit() *ImportAuditReport { return r.audit }

// ParkedGuests returns the aggregate parked-guest admission tracker.
func (r *WazeroRuntime) ParkedGuests() *ParkedGuestTracker { return r.parked }

// Close releases all parked guest reservations and closes the wazero runtime.
func (r *WazeroRuntime) Close(ctx context.Context) error {
	r.parked.ReleaseAll()
	return r.rt.Close(ctx)
}

// Execute instantiates a fresh guest module for inv, enforces configured
// output/time/memory/work boundaries, settles the workspace adapter, and
// releases all guest resources before returning.
func (r *WazeroRuntime) Execute(ctx context.Context, inv Invocation) (*ExecutionResult, error) {
	start := r.clock.Now()
	execCtx, cancel := context.WithCancel(ctx)
	if inv.Limits.Timeout > 0 {
		execCtx, cancel = context.WithTimeout(ctx, inv.Limits.Timeout)
	}
	defer cancel()

	latch := NewStopLatch(cancel)
	latch.now = r.clock.Now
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
	defer func() { _ = os.RemoveAll(invScratch) }()

	var stderrCapture bytes.Buffer
	stderrTarget := io.Writer(&stderrCapture)
	if inv.Stderr != nil {
		stderrTarget = io.MultiWriter(inv.Stderr, &stderrCapture)
	}
	sealedStdout := NewSealedWriter(inv.Stdout, latch, inv.Limits.MaxOutputBytes)
	sealedStderr := NewSealedWriter(stderrTarget, latch, inv.Limits.MaxOutputBytes)

	modCfg, wsFS := r.buildModuleConfig(execCtx, inv, argv, sealedStdout, sealedStderr, latch, meter, invScratch)

	if inv.ExecutionID != "" {
		defer r.parked.Release(inv.ExecutionID)
	}

	var (
		mod       api.Module
		runErr    error
		peakPages uint32
	)
	if inv.Limits.MaxGuestWork > 0 {
		targetMod, mErr := r.meteredModule(execCtx)
		if mErr != nil {
			return nil, fmt.Errorf("compile metered wasm module: %w", mErr)
		}
		// Instantiate without auto-running _start so we can seed __pw_fuel first.
		mod, runErr = r.rt.InstantiateModule(execCtx, targetMod, modCfg.WithStartFunctions())
		if runErr == nil && mod != nil {
			if g := mod.ExportedGlobal(FuelGlobalExportName); g != nil {
				if mg, ok := g.(api.MutableGlobal); ok {
					mg.Set(inv.Limits.MaxGuestWork)
				}
			}
			if startFn := mod.ExportedFunction("_start"); startFn != nil {
				_, runErr = startFn.Call(execCtx)
			}
			if g := mod.ExportedGlobal(FuelGlobalExportName); g != nil {
				rem := signedWASI64(g.Get())
				if rem < 0 {
					fuelUsed := inv.Limits.MaxGuestWork
					if fuelUsed < math.MaxUint64 {
						fuelUsed++
					}
					meter.SetGuestWork(fuelUsed)
					latch.Trigger(TerminalStop{
						Code:   StopWorkLimitExceeded,
						Reason: fmt.Sprintf("guest work fuel exhausted (limit %d)", inv.Limits.MaxGuestWork),
					})
				} else if uint64(rem) <= inv.Limits.MaxGuestWork {
					meter.SetGuestWork(inv.Limits.MaxGuestWork - uint64(rem))
				}
			}
		}
	} else {
		mod, runErr = r.rt.InstantiateModule(execCtx, r.compiled, modCfg)
	}

	var unclosedWriteDescs int64
	if wsFS != nil {
		unclosedWriteDescs = wsFS.OpenWriteDescriptors()
	}

	if mod != nil {
		if mem := mod.Memory(); mem != nil {
			peakPages = mem.Size() / 65536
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

	settleWazeroWorkspace(execCtx, inv.Workspace, res, latch)

	return res, nil
}

func settleWazeroWorkspace(ctx context.Context, workspace WorkspaceAdapter, res *ExecutionResult, latch *StopLatch) {
	if workspace != nil {
		report, settleErr := workspace.Settle(context.WithoutCancel(ctx), res.CleanCompletion)
		res.Settlement = report
		if settleErr != nil {
			res.CleanCompletion = false
			res.Diagnostics = append(res.Diagnostics, fmt.Sprintf("workspace settlement failed: %v", settleErr))
		}
		if report != nil {
			if len(report.Conflicts) > 0 {
				res.CleanCompletion = false
				latch.Trigger(TerminalStop{
					Code:   StopRevisionConflict,
					Reason: fmt.Sprintf("workspace settlement detected %d revision conflict(s)", len(report.Conflicts)),
				})
				res.Stop = latch.Stop()
				res.Diagnostics = append(res.Diagnostics, fmt.Sprintf("workspace settlement revision conflicts: %d", len(report.Conflicts)))
			}
			if report.PartialFailure != nil {
				res.CleanCompletion = false
				res.Diagnostics = append(res.Diagnostics, fmt.Sprintf("workspace settlement partial failure: %v", report.PartialFailure))
			}
		}
	}
}

func wasiClockResolution(nanos int64) sys.ClockResolution {
	return sys.ClockResolution(min(max(1, nanos), math.MaxUint32)) // #nosec G115 -- Clamp to the supported ABI range.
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
		WithNanosleep(func(ns int64) {
			if ns <= 0 {
				return
			}
			timer := time.NewTimer(time.Duration(ns))
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-execCtx.Done():
			}
		})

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

	errMsg := runErr.Error()
	if strings.Contains(strings.ToLower(errMsg), "memory") || strings.Contains(strings.ToLower(errMsg), "out of bounds") {
		latch.Trigger(TerminalStop{
			Code:   StopMemoryLimitExceeded,
			Reason: errMsg,
		})
	}
	res.ExitCode = 1
	res.Stop = latch.Stop()
	res.CleanCompletion = false
	res.Diagnostics = append(res.Diagnostics, errMsg)
}

// AuditModuleImports compiles wasmBytes with wazero and verifies every actual
// imported function against policy.
func AuditModuleImports(ctx context.Context, wasmBytes []byte, policy []WasmImportSpec) (*ImportAuditReport, error) {
	if len(wasmBytes) == 0 {
		return nil, fmt.Errorf("audit module imports: empty wasm binary")
	}
	rt := wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfigInterpreter())
	defer func() { _ = rt.Close(context.WithoutCancel(ctx)) }()

	compiled, err := rt.CompileModule(ctx, wasmBytes)
	if err != nil {
		return nil, fmt.Errorf("compile wasm for import audit: %w", err)
	}
	return AuditCompiledModule(compiled, policy), nil
}

// AuditCompiledModule inspects an already-compiled wazero module's imported
// functions against policy.
func AuditCompiledModule(compiled wazero.CompiledModule, policy []WasmImportSpec) *ImportAuditReport {
	imports := compiled.ImportedFunctions()
	observed := make([]WasmImportSpec, 0, len(imports))
	for _, fn := range imports {
		modName, fnName, ok := fn.Import()
		if !ok {
			continue
		}
		observed = append(observed, WasmImportSpec{Module: modName, Name: fnName, Kind: "func"})
	}
	return AuditObservedImports(observed, policy)
}
