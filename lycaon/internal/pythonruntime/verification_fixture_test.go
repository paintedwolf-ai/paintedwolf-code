package pythonruntime

import (
	"context"
	"fmt"
	"io"
	mathrand "math/rand"
	"runtime/debug"
	"sync"

	"github.com/tetratelabs/wazero"
	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"
)

// DeterministicEntropy supplies repeatable pseudo-random bytes for fixtures.
type DeterministicEntropy struct {
	mu  sync.Mutex
	rng *mathrand.Rand
}

// NewDeterministicEntropy creates a DeterministicEntropy from seed.
func NewDeterministicEntropy(seed int64) *DeterministicEntropy {
	return &DeterministicEntropy{rng: mathrand.New(mathrand.NewSource(seed))} // #nosec G404 -- Fixture entropy is deliberately reproducible.
}

func (e *DeterministicEntropy) Reader() io.Reader { return e }

func (e *DeterministicEntropy) Read(p []byte) (int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.rng.Read(p)
}

// AuditModuleImports compiles wasmBytes with wazero and verifies every actual
// imported function against policy.
func AuditModuleImports(ctx context.Context, wasmBytes []byte, policy []WasmImportSpec) (*ImportAuditReport, error) {
	if len(wasmBytes) == 0 {
		return nil, fmt.Errorf("audit module imports: empty wasm binary")
	}
	rt := wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfigInterpreter().WithDebugInfoEnabled(false))
	defer func() {
		_ = rt.Close(context.WithoutCancel(ctx))
		if len(wasmBytes) > 1<<20 {
			debug.FreeOSMemory()
		}
	}()

	compiled, err := rt.CompileModule(ctx, wasmBytes)
	if err != nil {
		return nil, fmt.Errorf("compile wasm for import audit: %w", err)
	}
	imports := compiled.ImportedFunctions()
	observed := make([]WasmImportSpec, 0, len(imports))
	for _, fn := range imports {
		modName, fnName, ok := fn.Import()
		if !ok {
			continue
		}
		observed = append(observed, WasmImportSpec{Module: modName, Name: fnName, Kind: "func"})
	}
	return AuditObservedImports(observed, policy), nil
}

// NewConfiguredRuntime constructs the explicitly requested backend (or
// DefaultBackendKind when cfg.Backend is empty). It NEVER silently falls back
// between backends.
func NewConfiguredRuntime(ctx context.Context, cfg RuntimeConfig) (Runtime, error) {
	backend := cfg.Backend
	if backend == "" {
		backend = DefaultBackendKind()
	}
	switch backend {
	case BackendNativeAOT:
		return NewNativeEngineRuntime(ctx, cfg)
	case BackendWazeroCompiler, BackendWazeroInterpreter:
		return newReferenceRuntime(ctx, cfg)
	default:
		return nil, fmt.Errorf("unsupported portable python runtime backend %q", backend)
	}
}

// NewNativeEngineRuntime verifies the staged native engine artifact, opens it
// via the pythonnative adapter, performs the fail-closed pw_py_engine_identity()
// + image pairing handshake, and initializes the engine. It fails explicitly
// when native capability is unavailable and NEVER silently falls back to wazero.
func NewNativeEngineRuntime(ctx context.Context, cfg RuntimeConfig) (Runtime, error) {
	return newNativeEngineRuntime(ctx, cfg, nil)
}

// OpenFlagsToOflag converts pythonruntime.OpenFlags into a wazero
// experimental/sys.Oflag bitmask.
func OpenFlagsToOflag(flags OpenFlags) experimentalsys.Oflag {
	var out experimentalsys.Oflag
	hasRead := flags&OpenRead != 0
	hasWrite := flags&OpenWrite != 0
	switch {
	case hasRead && hasWrite:
		out = experimentalsys.O_RDWR
	case hasWrite:
		out = experimentalsys.O_WRONLY
	default:
		out = experimentalsys.O_RDONLY
	}
	if flags&OpenCreate != 0 {
		out |= experimentalsys.O_CREAT
	}
	if flags&OpenExclusive != 0 {
		out |= experimentalsys.O_EXCL
	}
	if flags&OpenTruncate != 0 {
		out |= experimentalsys.O_TRUNC
	}
	if flags&OpenAppend != 0 {
		out |= experimentalsys.O_APPEND
	}
	if flags&OpenDirectory != 0 {
		out |= experimentalsys.O_DIRECTORY
	}
	if flags&OpenNoFollow != 0 {
		out |= experimentalsys.O_NOFOLLOW
	}
	return out
}
