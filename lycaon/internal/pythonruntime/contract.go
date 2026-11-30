package pythonruntime

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	mathrand "math/rand"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"
)

var (
	// ErrParkedBudgetExceeded is returned when parking a guest awaiting
	// approval would exceed aggregate parked-guest admission limits.
	ErrParkedBudgetExceeded = errors.New("parked guest aggregate budget exceeded")
	// ErrGuestAlreadyParked is returned when the same execution ID is parked twice.
	ErrGuestAlreadyParked = errors.New("execution already parked")
)

// Clock supplies wall and monotonic time to WASI guests. Production uses
// SystemClock; deterministic fixtures use FixedClock.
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

// FixedClock provides a controllable deterministic clock for test fixtures.
type FixedClock struct {
	mu        sync.Mutex
	wall      time.Time
	monotonic int64
}

// NewFixedClock returns a FixedClock initialized to wall.
func NewFixedClock(wall time.Time) *FixedClock {
	return &FixedClock{wall: wall.UTC()}
}

func (c *FixedClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.wall
}

func (c *FixedClock) MonotonicNanos() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.monotonic
}

func (c *FixedClock) WallResolutionNanos() int64      { return 1 }
func (c *FixedClock) MonotonicResolutionNanos() int64 { return 1 }

// Advance moves both wall and monotonic clocks forward by d.
func (c *FixedClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.wall = c.wall.Add(d)
	c.monotonic += d.Nanoseconds()
	c.mu.Unlock()
}

// Entropy supplies random bytes to WASI random_get.
type Entropy interface {
	Reader() io.Reader
}

// CryptoEntropy wires WASI random_get to Go's cryptographic random source.
type CryptoEntropy struct{}

func (CryptoEntropy) Reader() io.Reader { return rand.Reader }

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

// DefaultResourceLimits returns enforceable production defaults for a Portable
// Python invocation: 256 MiB linear memory, 50M guest fuel, 100k host ops,
// 64 KiB inline output, 16 MiB staged bytes, and 120s timeout.
func DefaultResourceLimits() ResourceLimits {
	return ResourceLimits{
		MaxMemoryPages: 4096,
		MaxGuestWork:   50_000_000,
		MaxHostWork:    100_000,
		MaxOutputBytes: 65536,
		MaxStagedBytes: 16 * 1024 * 1024,
		Timeout:        120 * time.Second,
	}
}

// ResourceUsage records observed resource consumption for an invocation.
type ResourceUsage struct {
	GuestWork       uint64        `json:"guest_work,omitempty"`
	HostWork        uint64        `json:"host_work,omitempty"`
	PeakMemoryPages uint32        `json:"peak_memory_pages,omitempty"`
	StdoutBytes     int64         `json:"stdout_bytes,omitempty"`
	StderrBytes     int64         `json:"stderr_bytes,omitempty"`
	StagedBytes     int64         `json:"staged_bytes,omitempty"`
	Duration        time.Duration `json:"duration"`
}

// ParkedGuestBudget caps aggregate resources retained by guests suspended
// awaiting human approval.
type ParkedGuestBudget struct {
	MaxParkedGuests        int   `json:"max_parked_guests,omitempty"`
	MaxRetainedMemoryBytes int64 `json:"max_retained_memory_bytes,omitempty"`
	MaxStagedBytes         int64 `json:"max_staged_bytes,omitempty"`
	MaxOpenDescriptors     int   `json:"max_open_descriptors,omitempty"`
	MaxReviewLeases        int   `json:"max_review_leases,omitempty"`
}

// ParkedGuestReservation describes the resources retained by one parked guest.
type ParkedGuestReservation struct {
	ExecutionID         string
	RetainedMemoryBytes int64
	StagedBytes         int64
	OpenDescriptors     int
	ReviewLeases        int
}

// ParkedGuestSnapshot reports current aggregate parked-guest resource usage.
type ParkedGuestSnapshot struct {
	ParkedGuests        int
	RetainedMemoryBytes int64
	StagedBytes         int64
	OpenDescriptors     int
	ReviewLeases        int
}

// ParkedGuestTracker accounts for retained module memory, staged bytes, open
// descriptors, and review leases while guests are suspended awaiting approval.
type ParkedGuestTracker struct {
	budget ParkedGuestBudget
	mu     sync.Mutex
	active map[string]ParkedGuestReservation
	usage  ParkedGuestSnapshot
}

// NewParkedGuestTracker constructs a tracker enforcing budget.
func NewParkedGuestTracker(budget ParkedGuestBudget) *ParkedGuestTracker {
	return &ParkedGuestTracker{
		budget: budget,
		active: make(map[string]ParkedGuestReservation),
	}
}

// Park reserves aggregate resources for a suspended guest.
func (t *ParkedGuestTracker) Park(res ParkedGuestReservation) error {
	if strings.TrimSpace(res.ExecutionID) == "" {
		return errors.New("parked guest reservation missing execution_id")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, exists := t.active[res.ExecutionID]; exists {
		return ErrGuestAlreadyParked
	}
	if t.budget.MaxParkedGuests > 0 && t.usage.ParkedGuests+1 > t.budget.MaxParkedGuests {
		return fmt.Errorf("%w: parked guests %d > %d", ErrParkedBudgetExceeded, t.usage.ParkedGuests+1, t.budget.MaxParkedGuests)
	}
	if t.budget.MaxRetainedMemoryBytes > 0 && t.usage.RetainedMemoryBytes+res.RetainedMemoryBytes > t.budget.MaxRetainedMemoryBytes {
		return fmt.Errorf("%w: retained memory %d > %d", ErrParkedBudgetExceeded, t.usage.RetainedMemoryBytes+res.RetainedMemoryBytes, t.budget.MaxRetainedMemoryBytes)
	}
	if t.budget.MaxStagedBytes > 0 && t.usage.StagedBytes+res.StagedBytes > t.budget.MaxStagedBytes {
		return fmt.Errorf("%w: staged bytes %d > %d", ErrParkedBudgetExceeded, t.usage.StagedBytes+res.StagedBytes, t.budget.MaxStagedBytes)
	}
	if t.budget.MaxOpenDescriptors > 0 && t.usage.OpenDescriptors+res.OpenDescriptors > t.budget.MaxOpenDescriptors {
		return fmt.Errorf("%w: open descriptors %d > %d", ErrParkedBudgetExceeded, t.usage.OpenDescriptors+res.OpenDescriptors, t.budget.MaxOpenDescriptors)
	}
	if t.budget.MaxReviewLeases > 0 && t.usage.ReviewLeases+res.ReviewLeases > t.budget.MaxReviewLeases {
		return fmt.Errorf("%w: review leases %d > %d", ErrParkedBudgetExceeded, t.usage.ReviewLeases+res.ReviewLeases, t.budget.MaxReviewLeases)
	}

	t.active[res.ExecutionID] = res
	t.usage.ParkedGuests++
	t.usage.RetainedMemoryBytes += res.RetainedMemoryBytes
	t.usage.StagedBytes += res.StagedBytes
	t.usage.OpenDescriptors += res.OpenDescriptors
	t.usage.ReviewLeases += res.ReviewLeases
	return nil
}

// Release deterministically releases a parked guest's reservation on
// settlement, cancellation, or restart.
func (t *ParkedGuestTracker) Release(executionID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	res, ok := t.active[executionID]
	if !ok {
		return false
	}
	delete(t.active, executionID)
	t.usage.ParkedGuests--
	t.usage.RetainedMemoryBytes -= res.RetainedMemoryBytes
	t.usage.StagedBytes -= res.StagedBytes
	t.usage.OpenDescriptors -= res.OpenDescriptors
	t.usage.ReviewLeases -= res.ReviewLeases
	return true
}

// ReleaseAll clears all parked reservations (e.g. on host restart or shutdown).
func (t *ParkedGuestTracker) ReleaseAll() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := len(t.active)
	clear(t.active)
	t.usage = ParkedGuestSnapshot{}
	return n
}

// Snapshot returns current aggregate parked-guest usage.
func (t *ParkedGuestTracker) Snapshot() ParkedGuestSnapshot {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.usage
}

// Invocation configures one fresh guest execution.
type Invocation struct {
	ExecutionID    string
	Actor          string
	View           string
	Surface        string
	Mode           ExecutionMode
	Code           string
	Script         string
	Module         string
	CLI            string
	CWD            string
	Args           []string
	Env            map[string]string
	Stdin          io.Reader
	Stdout         io.Writer
	Stderr         io.Writer
	Limits         ResourceLimits
	Workspace      WorkspaceAdapter
	Observer       OperationObserver
	StopLatch      *StopLatch
	ExtraSysMounts map[string]experimentalsys.FS
	HTTPBridgePath string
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
	ExecutionID     string            `json:"execution_id"`
	Backend         BackendKind       `json:"backend,omitempty"`
	EngineTag       string            `json:"engine_tag,omitempty"`
	ExitCode        int               `json:"exit_code"`
	CleanCompletion bool              `json:"clean_completion"`
	Stop            *TerminalStop     `json:"stop,omitempty"`
	Usage           ResourceUsage     `json:"usage"`
	Settlement      *SettlementReport `json:"settlement,omitempty"`
	GuestStderr     string            `json:"guest_stderr,omitempty"`
	Diagnostics     []string          `json:"diagnostics,omitempty"`
}

// Runtime executes isolated Portable Python invocations against a compiled
// immutable WASI image.
type Runtime interface {
	Execute(ctx context.Context, inv Invocation) (*ExecutionResult, error)
	Info() RuntimeInfo
	Manifest() *ImageManifest
	ImportAudit() *ImportAuditReport
	ParkedGuests() *ParkedGuestTracker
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
	ParkedBudget            ParkedGuestBudget
}

// CleanOrphanedScratchDirs removes any leftover per-invocation scratch
// directories (matching "pw-py-scratch-*") in scratchRoot left behind by a
// previously crashed or lost host process.
func CleanOrphanedScratchDirs(scratchRoot string) (int, error) {
	scratchRoot = strings.TrimSpace(scratchRoot)
	if scratchRoot == "" {
		return 0, nil
	}
	entries, err := os.ReadDir(scratchRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	removed := 0
	var firstErr error
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "pw-py-scratch-") {
			continue
		}
		if rmErr := os.RemoveAll(filepath.Join(scratchRoot, name)); rmErr != nil {
			if firstErr == nil {
				firstErr = rmErr
			}
			continue
		}
		removed++
	}
	return removed, firstErr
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
