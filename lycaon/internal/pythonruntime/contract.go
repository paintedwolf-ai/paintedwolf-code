package pythonruntime

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/policycode"
	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"
)

// Clock supplies wall and monotonic time to WASI guests.
type Clock interface {
	Now() time.Time
	MonotonicNanos() int64
	WallResolutionNanos() int64
	MonotonicResolutionNanos() int64
}

// SystemClock wires WASI clocks to the host OS wall and monotonic clocks.
type SystemClock struct {
	start time.Time
}

// NewSystemClock returns a SystemClock anchored at creation time for monotonic
// readings.
func NewSystemClock() *SystemClock {
	return &SystemClock{start: time.Now()}
}

func (c *SystemClock) Now() time.Time { return time.Now() }

func (c *SystemClock) MonotonicNanos() int64 {
	if c == nil || c.start.IsZero() {
		return time.Now().UnixNano()
	}
	return time.Since(c.start).Nanoseconds()
}

func (c *SystemClock) WallResolutionNanos() int64      { return 1000 }
func (c *SystemClock) MonotonicResolutionNanos() int64 { return 1 }

// Entropy supplies random bytes to WASI random_get.
type Entropy interface {
	Reader() io.Reader
}

// CryptoEntropy wires WASI random_get to Go's cryptographic random source.
type CryptoEntropy struct{}

func (CryptoEntropy) Reader() io.Reader { return rand.Reader }

// ExecutionMode identifies how an Invocation launches Python.
type ExecutionMode string

const (
	ModeCode   ExecutionMode = "code"
	ModeScript ExecutionMode = "script"
	ModeModule ExecutionMode = "module"
	ModeStdin  ExecutionMode = "stdin"
	ModeCLI    ExecutionMode = "cli"
)

// ResourceLimits bounds memory, guest/host work, output, staging, and wall
// time for a single invocation.
type ResourceLimits struct {
	MaxMemoryPages uint32        `json:"max_memory_pages,omitempty"`
	MaxGuestWork   uint64        `json:"max_guest_work,omitempty"`
	MaxHostWork    uint64        `json:"max_host_work,omitempty"`
	MaxOutputBytes int64         `json:"max_output_bytes,omitempty"`
	MaxStagedBytes int64         `json:"max_staged_bytes,omitempty"`
	Timeout        time.Duration `json:"timeout,omitempty"`
}

// ResourceUsage records observed resource consumption for an invocation.
type ResourceUsage struct {
	// GuestWork is zero, and absent from the encoded form, when the call had no
	// work limit: its module is then not metered. A metered call uses at least 1.
	GuestWork       uint64        `json:"guest_work,omitempty"`
	HostWork        uint64        `json:"host_work,omitempty"`
	PeakMemoryPages uint32        `json:"peak_memory_pages,omitempty"`
	StdoutBytes     int64         `json:"stdout_bytes,omitempty"`
	StderrBytes     int64         `json:"stderr_bytes,omitempty"`
	StagedBytes     int64         `json:"staged_bytes,omitempty"`
	Duration        time.Duration `json:"duration"`
}

// MountSpec describes one host-spelled document mount in an Invocation.
type MountSpec struct {
	GuestPath string
	Namespace Namespace
	RootID    string
	Branch    string
	Adapter   WorkspaceAdapter
	ReadOnly  bool
}

// Invocation configures one fresh guest execution.
type Invocation struct {
	ExecutionID       string
	Actor             string
	View              string
	Surface           string
	Mode              ExecutionMode
	Code              string
	Script            string
	Module            string
	CLI               string
	ConsoleEntry      string
	CWD               string
	Args              []string
	Env               map[string]string
	Stdin             io.Reader
	Stdout            io.Writer
	Stderr            io.Writer
	Limits            ResourceLimits
	Workspace         WorkspaceAdapter
	Mounts            []MountSpec
	ViewGate          *ViewGate
	TempGuestPath     string
	TempHostFS        experimentalsys.FS
	Observer          OperationObserver
	StopLatch         *StopLatch
	ExtraSysMounts    map[string]experimentalsys.FS
	HTTPBridgePath    string
	DatabaseNamespace string
}

// Validate checks that exactly one execution mode is configured with its
// required payload.
func (inv Invocation) Validate() error {
	switch inv.Mode {
	case ModeCode:
		if inv.Code == "" {
			return errors.New("invocation mode=code requires non-empty Code")
		}
	case ModeScript:
		if strings.TrimSpace(inv.Script) == "" {
			return errors.New("invocation mode=script requires non-empty Script")
		}
	case ModeModule:
		if strings.TrimSpace(inv.Module) == "" {
			return errors.New("invocation mode=module requires non-empty Module")
		}
	case ModeStdin:
		// Stdin may be empty (EOF).
	case ModeCLI:
		if strings.TrimSpace(inv.CLI) == "" {
			return errors.New("invocation mode=cli requires non-empty CLI")
		}
	default:
		return fmt.Errorf("unsupported invocation mode %q", inv.Mode)
	}
	return nil
}

// BuildArgv constructs the isolated CPython argv for inv.
func BuildArgv(inv Invocation) ([]string, error) {
	if err := inv.Validate(); err != nil {
		return nil, err
	}
	argv := []string{"python3", "-I", "-B"}
	switch inv.Mode {
	case ModeCode:
		argv = append(argv, "-c", inv.Code)
	case ModeScript:
		argv = append(argv, inv.Script)
	case ModeModule:
		argv = append(argv, "-m", inv.Module)
	case ModeStdin:
		argv = append(argv, "-")
	case ModeCLI:
		argv = append(argv, "-m", inv.CLI)
	}
	argv = append(argv, inv.Args...)
	return argv, nil
}

// ExecutionResult captures the trusted host outcome of one guest execution.
type ExecutionResult struct {
	ExecutionID     string              `json:"execution_id"`
	Backend         BackendKind         `json:"backend,omitempty"`
	EngineTag       string              `json:"engine_tag,omitempty"`
	ExitCode        int                 `json:"exit_code"`
	CleanCompletion bool                `json:"clean_completion"`
	Stop            *TerminalStop       `json:"stop,omitempty"`
	Usage           ResourceUsage       `json:"usage"`
	Settlement      *SettlementReport   `json:"settlement,omitempty"`
	OutsidePaths    *OutsidePathSummary `json:"-"`
	GuestStderr     string              `json:"guest_stderr,omitempty"`
	Diagnostics     []string            `json:"diagnostics,omitempty"`
}

// Runtime executes isolated Portable Python invocations against a compiled
// immutable WASI image.
type Runtime interface {
	Execute(ctx context.Context, inv Invocation) (*ExecutionResult, error)
	Info() RuntimeInfo
	Manifest() *ImageManifest
	ImportAudit() *ImportAuditReport
	Close(ctx context.Context) error
}

// RuntimeConfig configures a Portable Python execution backend.
type RuntimeConfig struct {
	Backend                 BackendKind
	EngineDir               string
	EngineManifestPath      string
	EngineManifest          *BundledEngineManifest
	WasmBytes               []byte
	ImageDir                string
	Manifest                *ImageManifest
	ImportPolicy            []WasmImportSpec
	EnforceImportAudit      bool
	UseTrustedBootstrap     bool
	ScratchRoot             string
	WorkspaceMount          string
	DefaultMemoryLimitPages uint32
	Clock                   Clock
	Entropy                 Entropy
}

// CleanOrphanedScratchDirs removes any leftover per-invocation scratch
// directories (matching "pw-py-scratch-*") in scratchRoot left behind by a
// previously crashed or lost host process, while preserving any directory held
// by an active OS invocation lease.
func CleanOrphanedScratchDirs(scratchRoot string) (int, error) {
	scratchRoot = strings.TrimSpace(scratchRoot)
	if scratchRoot == "" {
		return 0, nil
	}
	return cleanupStaleScratchPlatform(scratchRoot)
}

func normalizeGuestCWD(workspaceMount, raw string) string {
	mount := path.Clean("/" + strings.TrimPrefix(strings.TrimSpace(workspaceMount), "/"))
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "." || trimmed == "./" {
		return mount
	}
	if trimmed == mount || strings.HasPrefix(trimmed, mount+"/") {
		cleaned := path.Clean(trimmed)
		if cleaned == mount || strings.HasPrefix(cleaned, mount+"/") {
			return cleaned
		}
		return mount
	}
	cleaned := path.Clean(mount + "/" + strings.TrimPrefix(trimmed, "/"))
	if cleaned == mount || strings.HasPrefix(cleaned, mount+"/") {
		return cleaned
	}
	return mount
}

// ResolveImagePaths validates and returns absolute paths for the wasm binary
// and stdlib inside imageDir.
func ResolveImagePaths(imageDir string, m *ImageManifest) (wasmPath, stdlibPath, packagesPath string, err error) {
	if err := m.Validate(); err != nil {
		return "", "", "", err
	}
	absDir, err := filepath.Abs(imageDir)
	if err != nil {
		return "", "", "", err
	}
	wasmPath, err = resolveInsideDir(absDir, m.Interpreter.WasmPath)
	if err != nil {
		return "", "", "", err
	}
	stdlibPath, err = resolveInsideDir(absDir, m.Interpreter.StdlibPath)
	if err != nil {
		return "", "", "", err
	}
	if m.PackagesRoot != "" {
		packagesPath, err = resolveInsideDir(absDir, m.PackagesRoot)
		if err != nil {
			return "", "", "", err
		}
	}
	return wasmPath, stdlibPath, packagesPath, nil
}

func settlePythonWorkspace(ctx context.Context, workspace WorkspaceAdapter, res *ExecutionResult, latch *StopLatch) {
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
					Code:   policycode.CommandRevisionConflict,
					Reason: fmt.Sprintf("workspace settlement detected %d revision conflict(s)", len(report.Conflicts)),
				})
				res.Stop = latch.Stop()
				res.Diagnostics = append(res.Diagnostics, fmt.Sprintf("workspace settlement revision conflicts: %d", len(report.Conflicts)))
			}
			if report.PartialFailure != nil {
				res.CleanCompletion = false
				var reject interface {
					error
					RejectionCode() string
				}
				if errors.As(report.PartialFailure, &reject) {
					if code, ok := policycode.Resolve(reject.RejectionCode()); ok {
						latch.Trigger(TerminalStop{
							Code:   code,
							Reason: reject.Error(),
						})
						res.Stop = latch.Stop()
					}
				}
				res.Diagnostics = append(res.Diagnostics, fmt.Sprintf("workspace settlement partial failure: %v", report.PartialFailure))
			}
		}
	}
}
