// Package portablepython composes the Portable Python vertical production
// path: verified WASI image discovery and compilation, manifest-backed catalog
// and read-only pip inventory, a workspace overlay and settlement for each
// invocation, admission, host-mediated HTTP and static preview dispatch.
package portablepython

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/google/uuid"
	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/personwait"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythoncatalog"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/pythonhttp"
	"github.com/lycaon/lycaon/internal/pythonnative"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

const (
	// EnvImageDir overrides the Portable Python image directory location.
	EnvImageDir = "PW_PORTABLE_PYTHON_IMAGE_DIR"

	// Production default resource limits applied whenever ToolRequest.Limits
	// leaves a field unset (zero).
	DefaultMaxMemoryPages    uint32 = 4096             // 256 MiB Wasm linear memory
	DefaultMaxGuestWork      uint64 = 2_000_000_000    // deterministic Wasm loop-fuel cap (allows stdlib + bundled package imports)
	DefaultMaxHostWork       uint64 = 100_000          // host work unit cap
	DefaultMaxOutputBytes    int64  = 1024 * 1024      // 1 MiB WASI stream capture bound
	DefaultMaxStagedBytes    int64  = 16 * 1024 * 1024 // 16 MiB staged overlay bound
	DefaultInlineBudgetBytes int    = 65536            // 64 KiB inline tool output budget

	defaultExecutionTimeout = 120 * time.Second
)

var protectedPaths = []string{
	".git/hooks",
	".git/config",
	".git/HEAD",
	".git/refs",
	".ssh",
	".gnupg",
	".aws",
	".kube",
}

// ProtectedPath reports whether path is an entry below root that a program uses
// only on a person's answer, however its volume compares names.
func ProtectedPath(root, path string) bool {
	return slices.ContainsFunc(protectedPaths, func(protected string) bool {
		return confine.PathAtOrUnder(path, filepath.Join(root, filepath.FromSlash(protected)))
	})
}

// protectedOperation reports an operation on a protected entry that raises no
// question: asks says whether opening the file, or changing it, would.
func protectedOperation(roots []pythondocuments.HostRootConfig, asks func(path string, write bool) bool) func(pythonruntime.ReachedOperation) bool {
	return func(op pythonruntime.ReachedOperation) bool {
		target, dir := op.Target, string(filepath.Separator)
		if at := slices.IndexFunc(roots, func(r pythondocuments.HostRootConfig) bool { return r.ID == target.RootID && r.Branch == target.Branch }); at >= 0 {
			dir = roots[at].Dir
		}
		path := filepath.Join(dir, filepath.FromSlash(target.RelPath))
		if !ProtectedPath(dir, path) {
			return false
		}
		if asks == nil {
			return true
		}
		change := op.Family == pythonruntime.EffectFilesystemWrite
		flags, opens := op.Args["flags"].(uint32)
		if !change && !opens || change && !asks(path, true) {
			return true
		}
		if !opens || !pythonruntime.OpenFlags(flags).ReadsExistingContent() {
			return false
		}
		info, err := os.Lstat(path)
		return err == nil && info.IsDir() || !asks(path, false)
	}
}

// DiscoverImageDir resolves the Portable Python image directory from
// PW_PORTABLE_PYTHON_IMAGE_DIR or standard Painted Wolf app data locations.
func DiscoverImageDir() (string, error) {
	if envDir := strings.TrimSpace(os.Getenv(EnvImageDir)); envDir != "" {
		if hasImageManifest(envDir) {
			return filepath.Abs(envDir)
		}
		return "", fmt.Errorf("%s=%q does not contain image-manifest.json", EnvImageDir, envDir)
	}

	candidates := standardImageDirCandidates()
	for _, cand := range candidates {
		if hasImageManifest(cand) {
			return filepath.Abs(cand)
		}
	}
	return "", fmt.Errorf("portable python image not found (checked %s and %d standard locations)", EnvImageDir, len(candidates))
}

func standardImageDirCandidates() []string {
	var out []string
	// 1. Official Painted Wolf bundled engine root (macOS .app/Contents/Resources/engine-root,
	// Linux packaged engine-root, Nix generation engine-root, or LYCAON_ENGINE_ROOT).
	if engineRoot := strings.TrimSpace(configlayout.EngineRoot()); engineRoot != "" {
		out = append(out,
			filepath.Join(engineRoot, "portable-python", "image"),
			filepath.Join(engineRoot, "portable-python"),
		)
	}
	// 2. Beside the running binary (installed bundle / packaged release layouts).
	if exe, err := os.Executable(); err == nil && exe != "" {
		exeDir := filepath.Dir(exe)
		out = append(out,
			filepath.Join(exeDir, "portable-python", "image"),
			filepath.Join(exeDir, "..", "share", "paintedwolf", "portable-python", "image"),
			filepath.Join(exeDir, "..", "Resources", "portable-python", "image"),
			filepath.Join(exeDir, "..", "Resources", "engine-root", "portable-python", "image"),
		)
	}
	// 3. Active Painted Wolf configdir root.
	if cfgRoot, err := configdir.Root(); err == nil && cfgRoot != "" {
		out = append(out, filepath.Join(cfgRoot, "portable-python", "image"))
	}
	// 4. Standard user data directories (declared via pythonnative platform adapter).
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		channel := configdir.ChannelDirName()
		for _, dir := range pythonnative.UserDataDirs(home, channel) {
			out = append(out, filepath.Join(dir, "image"))
		}
	}
	return out
}

func hasImageManifest(dir string) bool {
	if strings.TrimSpace(dir) == "" {
		return false
	}
	info, err := os.Stat(filepath.Join(dir, "image-manifest.json")) //nolint:gosec // Discovery checks a fixed manifest filename in the configured install directory.
	return err == nil && !info.IsDir()
}

// ServiceConfig configures a reusable Portable Python Service.
type ServiceConfig struct {
	// ImageDir overrides DiscoverImageDir when non-empty.
	ImageDir string
	// Backend explicitly selects the execution backend (wazero-compiler,
	// wazero-interpreter, or native-aot). When empty, uses the build-configured
	// default (or native-aot when EngineDir is explicitly provided). Never
	// silently falls back between backends.
	Backend pythonruntime.BackendKind
	// EngineDir overrides staged native engine discovery when non-empty.
	EngineDir string
	// EngineManifestPath optionally overrides bundled-manifest.yaml.
	EngineManifestPath string
	// EngineManifest optionally supplies a pre-parsed BundledEngineManifest.
	EngineManifest *pythonruntime.BundledEngineManifest
	// ScratchRoot is the host directory mounted at /tmp inside WASI guests.
	// If empty, a temporary directory is created and removed on Close.
	ScratchRoot string
	// DefaultMemoryLimitPages optionally caps Wasm linear memory pages.
	DefaultMemoryLimitPages uint32
	// Clock supplies wall/monotonic time to WASI guests and admission records.
	Clock pythonruntime.Clock
	// Entropy supplies randomness to WASI guests.
	Entropy pythonruntime.Entropy
	// JobRegistry is the default SessionJobRegistry for preview listeners.
	JobRegistry pythonadmission.SessionJobRegistry
	// SecretScreener screens stdout/stderr/HTTP/evidence before returning or storing.
	// Defaults to pythonevidence.TestSecretScreener{} when nil.
	SecretScreener pythonevidence.SecretScreener
	// RetainedStore holds bounded overflow stdout/stderr artifacts.
	// Defaults to an in-memory RetainedArtifactStore backed by SecretScreener.
	RetainedStore *pythonevidence.RetainedArtifactStore
	// StreamPort optionally exposes the disk-backed RetainedStreamPort for reopen reads.
	StreamPort pythonevidence.RetainedStreamPort
	// ReceiptSink optionally receives each execution, admission and publication receipt.
	ReceiptSink pythonevidence.ReceiptSink
	// ReceiptStore optionally persists one bounded, screened receipt row per call
	// in the session SQLite store.
	ReceiptStore pythonevidence.ReceiptStore
	// InlineBudgetBytes caps inline stdout/stderr returned to the caller (default 65536).
	InlineBudgetBytes int
	// DefaultTLS supplies request-scoped trust for a test receiver.
	DefaultTLS *outboundhttp.ClientTLS
}

// Service owns a verified, compiled Portable Python WASI runtime and
// constructs per-invocation document overlays, admission observers, host HTTP
// transports, and preview listeners.
type Service struct {
	imageDir        string
	ownedScratch    string
	runtime         pythonruntime.Runtime
	runtimeManifest *pythonruntime.ImageManifest
	catalogManifest pythoncatalog.ImageManifest
	clock           pythonruntime.Clock
	workClock       personwait.Clock
	jobRegistry     pythonadmission.SessionJobRegistry
	screener        pythonevidence.SecretScreener
	retainedStore   *pythonevidence.RetainedArtifactStore
	streamPort      pythonevidence.RetainedStreamPort
	receiptSink     pythonevidence.ReceiptSink
	receiptStoreMu  sync.RWMutex
	receiptStore    pythonevidence.ReceiptStore
	settlementStore *SettlementStore
	inlineBudget    int
	httpReadTimer   atomic.Pointer[outboundhttp.IdleTimerFactory]
	defaultTLS      atomic.Pointer[outboundhttp.ClientTLS]
	lifecycleMu     sync.Mutex
	closing         bool
	closeOnce       sync.Once
	closeErr        error
	inFlight        sync.WaitGroup
	nextCall        uint64
	activeCalls     map[uint64]context.CancelFunc
	activePreviews  map[string]*pythonadmission.PreviewListener
}

// NewService discovers, loads, and verifies the Portable Python image, compiles
// python.wasm once with EnforceImportAudit=true and UseTrustedBootstrap=true,
// and returns a reusable Service.
func NewService(ctx context.Context, cfg ServiceConfig) (*Service, error) {
	imageDir := strings.TrimSpace(cfg.ImageDir)
	if imageDir == "" {
		var err error
		imageDir, err = DiscoverImageDir()
		if err != nil {
			return nil, err
		}
	}
	absImageDir, err := filepath.Abs(imageDir)
	if err != nil {
		return nil, fmt.Errorf("resolve image dir: %w", err)
	}

	manifestPath := filepath.Join(absImageDir, "image-manifest.json")
	rtManifest, err := pythonruntime.LoadImageManifest(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("load runtime image manifest: %w", err)
	}
	catManifest, err := pythoncatalog.LoadImageManifest(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("load catalog image manifest: %w", err)
	}

	scratchRoot := strings.TrimSpace(cfg.ScratchRoot)
	var ownedScratch string
	if scratchRoot == "" {
		dir, err := os.MkdirTemp("", "pw-portable-python-scratch-*")
		if err != nil {
			return nil, fmt.Errorf("create scratch dir: %w", err)
		}
		scratchRoot = dir
		ownedScratch = dir
	}

	clk := cfg.Clock
	if clk == nil {
		clk = pythonruntime.NewSystemClock()
	}
	ent := cfg.Entropy
	if ent == nil {
		ent = pythonruntime.CryptoEntropy{}
	}

	defaultMemPages := cfg.DefaultMemoryLimitPages
	if defaultMemPages == 0 {
		defaultMemPages = DefaultMaxMemoryPages
	}
	engineDir := strings.TrimSpace(cfg.EngineDir)
	if engineDir == "" && (cfg.Backend == "" || cfg.Backend == pythonruntime.BackendNativeAOT) {
		if root := strings.TrimSpace(configlayout.EngineRoot()); root != "" {
			if found, dErr := pythonruntime.DiscoverEngineDir(root); dErr == nil {
				engineDir = found
			}
		}
		if engineDir == "" {
			sibling := filepath.Join(filepath.Dir(absImageDir), "engine")
			if info, sErr := os.Stat(filepath.Join(sibling, "artifact-manifest.json")); sErr == nil && !info.IsDir() {
				engineDir = sibling
			}
		}
	}
	rt, err := pythonruntime.NewVerifiedRuntime(ctx, pythonruntime.RuntimeConfig{
		Backend:                 cfg.Backend,
		EngineDir:               engineDir,
		EngineManifestPath:      cfg.EngineManifestPath,
		EngineManifest:          cfg.EngineManifest,
		ImageDir:                absImageDir,
		Manifest:                rtManifest,
		EnforceImportAudit:      true,
		UseTrustedBootstrap:     true,
		ScratchRoot:             scratchRoot,
		DefaultMemoryLimitPages: defaultMemPages,
		Clock:                   clk,
		Entropy:                 ent,
	})
	if err != nil {
		if ownedScratch != "" {
			_ = os.RemoveAll(ownedScratch)
		}
		return nil, fmt.Errorf("initialize portable python runtime: %w", err)
	}

	jobReg := cfg.JobRegistry
	if jobReg == nil {
		jobReg = pythonadmission.NewMemorySessionJobRegistry()
	}
	screener := cfg.SecretScreener
	if screener == nil {
		screener = pythonevidence.TestSecretScreener{}
	}
	retained := cfg.RetainedStore
	if retained == nil {
		retained = pythonevidence.NewTestRetainedArtifactStore(pythonevidence.RetainedArtifactConfig{
			Screener: screener,
			Now:      clk.Now,
		})
	}
	inlineBudget := cfg.InlineBudgetBytes
	if inlineBudget <= 0 {
		inlineBudget = DefaultInlineBudgetBytes
	}

	svc := &Service{
		imageDir:        absImageDir,
		ownedScratch:    ownedScratch,
		runtime:         rt,
		runtimeManifest: rtManifest,
		catalogManifest: catManifest,
		clock:           clk,
		jobRegistry:     jobReg,
		screener:        screener,
		retainedStore:   retained,
		streamPort:      cfg.StreamPort,
		receiptSink:     cfg.ReceiptSink,
		receiptStore:    cfg.ReceiptStore,
		inlineBudget:    inlineBudget,
		activePreviews:  make(map[string]*pythonadmission.PreviewListener),
	}
	svc.defaultTLS.Store(cfg.DefaultTLS)
	return svc, nil
}

// ImageDir returns the verified image directory path.
func (s *Service) ImageDir() string { return s.imageDir }

// CatalogManifest returns the verified pythoncatalog.ImageManifest loaded from
// the image's shared image-manifest.json.
func (s *Service) CatalogManifest() pythoncatalog.ImageManifest { return s.catalogManifest }

// RuntimeManifest returns the verified pythonruntime.ImageManifest.
func (s *Service) RuntimeManifest() *pythonruntime.ImageManifest { return s.runtimeManifest }

// Runtime returns the underlying Portable Python execution runtime.
func (s *Service) Runtime() pythonruntime.Runtime { return s.runtime }

// RuntimeInfo reports the active execution backend and verified native engine
// identity (when running on the native AOT backend).
func (s *Service) RuntimeInfo() pythonruntime.RuntimeInfo {
	if s == nil || s.runtime == nil {
		return pythonruntime.RuntimeInfo{}
	}
	return s.runtime.Info()
}

// ReceiptStore returns the session store's receipt rows, if configured.
func (s *Service) ReceiptStore() pythonevidence.ReceiptStore {
	s.receiptStoreMu.RLock()
	defer s.receiptStoreMu.RUnlock()
	return s.receiptStore
}

// SetReceiptStore sets the store that ReceiptStore returns.
func (s *Service) SetReceiptStore(store pythonevidence.ReceiptStore) {
	s.receiptStoreMu.Lock()
	s.receiptStore = store
	s.receiptStoreMu.Unlock()
}

// SetSettlementStore sets where settlements are kept. Without one, a program's
// changes are still made, but a repeated call or a restart cannot finish them.
func (s *Service) SetSettlementStore(store *SettlementStore) {
	s.receiptStoreMu.Lock()
	s.settlementStore = store
	s.receiptStoreMu.Unlock()
}

// Settlements returns where settlements are kept. It is nil without a store.
func (s *Service) Settlements() *SettlementStore { return s.settlements() }

// StopSettlements ends what is left to do for sessions that are being deleted.
func (s *Service) StopSettlements(ctx context.Context, sessionIDs []string) error {
	return s.settlements().Stop(ctx, sessionIDs)
}

// SecretScreener returns the active secret screener used by this Service.
func (s *Service) SecretScreener() pythonevidence.SecretScreener { return s.screener }

// SetHTTPReadTimer supplies the per-response timer used by the native HTTP client.
func (s *Service) SetHTTPReadTimer(f outboundhttp.IdleTimerFactory) { s.httpReadTimer.Store(&f) }

// SetDefaultTLS supplies the roots used by the native client for test receivers.
func (s *Service) SetDefaultTLS(material *outboundhttp.ClientTLS) { s.defaultTLS.Store(material) }

// ActivePreviewJobs returns snapshots of all currently active supervised
// preview listeners owned by this Service.
func (s *Service) ActivePreviewJobs() []pythonadmission.PreviewListenerRecord {
	if s == nil {
		return nil
	}
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	out := make([]pythonadmission.PreviewListenerRecord, 0, len(s.activePreviews))
	for id, pl := range s.activePreviews {
		if !pl.Active() {
			if !pl.Record().StoppedAt.IsZero() {
				delete(s.activePreviews, id)
			}
			continue
		}
		out = append(out, pl.Record())
	}
	return out
}

// StopPreviewJob stops a supervised preview listener by its JobID and
// unregisters it from the session job registry.
func (s *Service) StopPreviewJob(ctx context.Context, jobID string) error {
	if s == nil {
		return errors.New("portable python service is not initialized")
	}
	s.lifecycleMu.Lock()
	pl, ok := s.activePreviews[jobID]
	if ok && pl != nil {
		s.inFlight.Add(1)
		defer s.inFlight.Done()
		delete(s.activePreviews, jobID)
	}
	s.lifecycleMu.Unlock()
	if !ok || pl == nil {
		return fmt.Errorf("preview job %q not found", jobID)
	}
	return pl.Stop(ctx)
}

// SettlementOptions says for whom a request saves what its program changes, and
// who answers for the changes to files.
type SettlementOptions struct {
	ProjectID string
	Call      SettlementCall
	// ReviewFiles describes all file changes of a program and asks for them
	// together. Without it, no answer is needed.
	ReviewFiles func(ctx context.Context, changes []pythondocuments.StagedFileMutation) (FileReview, error)
}

// ToolRequest configures one invocation of Service.ExecuteTool.
type ToolRequest struct {
	Databases  DatabaseAccess
	Settlement SettlementOptions
	// RawArgs, when non-nil, is validated via pythoncatalog.ValidateDirectToolArgs
	// and populates Mode, Code, Script, Module, CWD, and Args.
	RawArgs map[string]any

	ExecutionID        string
	CallID             string
	SessionID          string
	CheckoutID         string
	Actor              string
	View               string
	Surface            string
	InitiatingTool     string
	ReadOnly           bool
	ManagedRequestHelp bool

	Mode            pythonruntime.ExecutionMode
	Code            string
	Script          string
	SubmittedScript string
	Module          string
	CLI             string
	CWD             string
	Args            []string
	Env             map[string]string
	Stdin           io.Reader

	// Host-spelled layout constraints and shared untracked temp configuration.
	TempLayout TempLayoutConfig

	// Workspace backing: supply either Store (+ RootSpecs) or Roots (+ optional Editor / MutationDoor).
	Store        pythondocuments.DocumentStore
	RootSpecs    []pythondocuments.RootSpec
	Roots        []pythondocuments.HostRootConfig
	Editor       pythondocuments.EditorBridge
	MutationDoor pythondocuments.MutationDoor
	// ReadRules may be nil: no rule holds a file.
	ReadRules pythondocuments.ReadRules
	// FileAsks may be nil: no question opens a protected entry.
	FileAsks func(path string, write bool) bool

	// Admission & authority configuration.
	AllowedEffects *pythonadmission.AllowedEffects
	Policy         pythonadmission.PolicyEvaluator

	// Host-mediated HTTP configuration for requests.Session.
	HTTP pythonhttp.HTTPAuthority

	Limits            pythonruntime.ResourceLimits
	InlineBudgetBytes int
}

// TempLayoutConfig configures host-spelled layout exclusions and shared untracked temp.
type TempLayoutConfig struct {
	BlockedPaths    []string
	SharedTempDir   string
	AllowSharedTemp bool
}

// ToolResponse carries the complete trusted host outcome of ExecuteTool.
type ToolResponse struct {
	Workspace                WorkspaceUsage                         `json:"workspace"`
	Databases                *DatabaseSettlement                    `json:"databases,omitempty"`
	DatabaseRefusals         *DatabaseRefusals                      `json:"database_refusals,omitempty"`
	Untrusted                bool                                   `json:"untrusted,omitempty"`
	ReadRefused              *toolrejection.ToolReject              `json:"-"`
	DatabaseEffects          DatabaseEffects                        `json:"-"`
	UnlistedValues           []shell.UnlistedValue                  `json:"-"`
	UnresolvedPlaces         []pythonruntime.ReferencePlace         `json:"-"`
	OutsidePaths             *pythonruntime.OutsidePathSummary      `json:"-"`
	ExecutionID              string                                 `json:"execution_id"`
	Backend                  pythonruntime.BackendKind              `json:"backend,omitempty"`
	EngineTag                string                                 `json:"engine_tag,omitempty"`
	ExitCode                 int                                    `json:"exit_code"`
	CleanCompletion          bool                                   `json:"clean_completion"`
	Stdout                   string                                 `json:"stdout,omitempty"`
	Stderr                   string                                 `json:"stderr,omitempty"`
	InlineBudgetBytes        int                                    `json:"inline_budget_bytes,omitempty"`
	StdoutTruncated          bool                                   `json:"stdout_truncated,omitempty"`
	StderrTruncated          bool                                   `json:"stderr_truncated,omitempty"`
	StdoutCut                bool                                   `json:"-"`
	StderrCut                bool                                   `json:"-"`
	RetainedStdoutArtifactID string                                 `json:"retained_stdout_artifact_id,omitempty"`
	RetainedStderrArtifactID string                                 `json:"retained_stderr_artifact_id,omitempty"`
	RedactedCount            int                                    `json:"redacted_count,omitempty"`
	Stop                     *pythonruntime.TerminalStop            `json:"stop,omitempty"`
	Settlement               *pythonruntime.SettlementReport        `json:"settlement,omitempty"`
	SharedTempChanged        bool                                   `json:"-"`
	PreviewRecord            *pythonadmission.PreviewListenerRecord `json:"preview,omitempty"`
	Diagnostic               *pythoncatalog.Diagnostic              `json:"diagnostic,omitempty"`
	RuntimeDiagnostics       []string                               `json:"runtime_diagnostics,omitempty"`
	Usage                    pythonruntime.ResourceUsage            `json:"usage"`
	ReceiptID                string                                 `json:"-"`
	Preview                  *pythonadmission.PreviewListener       `json:"-"`
	AdmissionEvidence        *pythonadmission.MemoryEvidenceStore   `json:"-"`
	DocumentEvidence         *pythondocuments.EvidenceLog           `json:"-"`
}

func (s *Service) packageHelp(ctx context.Context, req ToolRequest, execID string) (string, error) {
	ordinary := pythoncatalog.RenderTargetedHelp(s.catalogManifest, strings.Join(req.Args, " "), req.ManagedRequestHelp)
	if len(req.Args) != 1 || !strings.EqualFold(req.Args[0], pythonruntime.DatabaseModule) || req.Databases.Open == nil || req.Databases.Help == nil || !s.WorkspaceAvailable() {
		return ordinary, ctx.Err()
	}
	// A refused or revoked optional frame must not suppress ordinary
	// sqlite3 help or expose host diagnostics. Preserve caller cancellation.
	d := req.Databases.Open(ctx, execID)
	if d.Close != nil {
		defer d.Close()
	}
	if d.Fault != nil || len(d.Order) == 0 || d.Validate == nil {
		return ordinary, ctx.Err()
	}
	for _, basename := range d.Order {
		if d.Validate(ctx, basename) != nil {
			continue
		}
		text, err := req.Databases.Help(ctx, d.Namespace, basename, d.Writable[basename])
		if err != nil {
			return "", err
		}
		if text == "" {
			continue
		}
		if d.Validate(ctx, basename) != nil {
			break
		}
		return ordinary + "\n" + text, ctx.Err()
	}
	return ordinary, ctx.Err()
}

// ExecuteTool validates direct tool arguments (when RawArgs is supplied),
// handles manifest-backed read-only pip inventory and on-demand help,
// dispatches unshadowed `python -m http.server` to StartPreviewListener, and
// executes code/script/module/cli/stdin inside real CPython/WASI with full
// overlay settlement, admission observation, and host-mediated requests.Session.
func (s *Service) ExecuteTool(ctx context.Context, req ToolRequest) (*ToolResponse, error) {
	if s == nil || s.runtime == nil {
		return nil, errors.New("portable python service is not initialized")
	}

	ctx, release, err := s.admit(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	if req.RawArgs != nil {
		validated, err := pythoncatalog.ValidateDirectToolArgs(req.RawArgs)
		if err != nil {
			return nil, err
		}
		req.Mode = catalogModeToRuntimeMode(validated.Mode)
		req.Code = validated.Code
		req.Script = validated.Script
		req.Module = validated.Module
		req.CWD = validated.Cwd
		req.Args = validated.Args
	}

	execID := strings.TrimSpace(req.ExecutionID)
	if execID == "" {
		execID = s.newDurableExecutionID()
	}

	// 1. Read-only pip inventory and on-demand package help directly from the
	// verified manifest (no WASI startup required).
	if req.Mode == pythonruntime.ModeModule && strings.TrimSpace(req.Module) == pythoncatalog.ModulePip {
		return s.executePipModule(execID, req.Args, req.ManagedRequestHelp)
	}
	if req.Mode == pythonruntime.ModeModule && strings.TrimSpace(req.Module) == pythoncatalog.ModulePackageHelp {
		help, err := s.packageHelp(ctx, req, execID)
		if err != nil {
			return nil, err
		}
		return &ToolResponse{
			ExecutionID:     execID,
			ExitCode:        0,
			CleanCompletion: true,
			Stdout:          help,
		}, nil
	}

	var consoleEntry string
	if req.Mode == pythonruntime.ModeCLI {
		root, err := os.OpenRoot(filepath.Join(s.imageDir, s.catalogManifest.PackagesRoot))
		if err != nil {
			return nil, fmt.Errorf("open verified Python packages: %w", err)
		}
		entry, diagnostic := s.catalogManifest.ConsoleEntry(root.FS(), req.CLI)
		if err := root.Close(); err != nil {
			return nil, fmt.Errorf("close verified Python packages: %w", err)
		}
		if diagnostic != nil {
			return &ToolResponse{ExecutionID: execID, ExitCode: 1, Diagnostic: diagnostic, Stderr: diagnostic.Format(), Stop: &pythonruntime.TerminalStop{Code: policycode.CommandOperandInvalid, Reason: diagnostic.Message}}, nil
		}
		consoleEntry = entry
	}
	return s.executeToolInvocation(ctx, req, execID, consoleEntry)
}

func (s *Service) executeToolInvocation(ctx context.Context, req ToolRequest, execID, consoleEntry string) (*ToolResponse, error) {
	memAdm, memDoc := pythonadmission.NewMemoryEvidenceStore(), pythondocuments.NewEvidenceLog()

	// Apply production default limits whenever any limit field is unset.
	limits := applyDefaultLimits(req.Limits)

	store, rootSpecs := buildDocumentStore(req)
	reads := &readGuard{rules: req.ReadRules}
	overlay := pythondocuments.NewOverlayAdapter(pythondocuments.OverlayConfig{
		ExecutionID:    execID,
		Store:          store,
		Roots:          rootSpecs,
		CWD:            req.CWD,
		BlockedPaths:   req.TempLayout.BlockedPaths,
		SharedTempPath: req.TempLayout.SharedTempDir,
		Evidence:       memDoc,
		ReadRules:      reads,
		Now:            s.clock.Now,
	})
	defer overlay.Close()
	settlements := s.settlements()
	// The program must see what an earlier one of its chat decided.
	if err := settlements.Resume(ctx, req.SessionID); err != nil {
		return nil, fmt.Errorf("finish earlier Python changes: %w", err)
	}
	releaseExec, err := settlements.Acquire(ctx, execID)
	if err != nil {
		return nil, err
	}
	defer releaseExec()
	prior, err := replaySettlement(ctx, req, execID, settlements, rootSpecs)
	if err != nil {
		return nil, err
	}
	if prior != nil {
		prior.DocumentEvidence = memDoc
		return prior, nil
	}

	execCtx, end := context.WithCancelCause(ctx)
	cancel := func() { end(context.Canceled) }
	defer cancel()
	stopLatch := pythonruntime.NewStopLatch(cancel)
	reads.latch = stopLatch

	observer := pythonadmission.NewAdmissionObserver(pythonadmission.ObserverConfig{
		ExecutionID:    execID,
		CallID:         req.CallID,
		Actor:          req.Actor,
		View:           req.View,
		Surface:        req.Surface,
		ReadOnly:       req.ReadOnly,
		AllowedEffects: req.AllowedEffects,
		Protected:      protectedOperation(req.Roots, req.FileAsks),
		MaxHostWork:    limits.MaxHostWork,
		StopLatch:      stopLatch,
		Clock:          s.clock,
		Policy:         req.Policy,
		Evidence:       memAdm,
	})

	if req.Mode == pythonruntime.ModeModule && strings.TrimSpace(req.Module) == "http.server" {
		selected, _ := pythonadmission.CheckStdlibHTTPServerSelected(execCtx, overlay, req.CWD)
		if selected {
			reads.serving = true
			startedAt := s.clock.Now().UTC()
			resp, err := s.executePreview(execCtx, req, execID, overlay, observer, stopLatch, memAdm, memDoc)
			if err == nil {
				s.finalizeResponse(ctx, req, resp, startedAt, memAdm, memDoc)
			}
			return resp, err
		}
	}

	execCtx, err = s.prepareAndLimitRunTime(execCtx, stopLatch, &limits, end)
	if err != nil {
		return nil, err
	}
	if execCtx.Err() != nil {
		startedAt := s.clock.Now().UTC()
		var stop pythonruntime.TerminalStop
		if stopLatch != nil {
			if existing := stopLatch.Stop(); existing != nil {
				stop = *existing
			}
		}
		if stop.Code.IsZero() {
			cause := context.Cause(execCtx)
			code := policycode.PythonCancelled
			reason := cause.Error()
			if errors.Is(cause, errRuntimePrepareTimedOut) {
				code = policycode.PythonWorkLimitExceeded
				reason = errRuntimePrepareTimedOut.Error()
			}
			stop = pythonruntime.TerminalStop{
				Code:   code,
				Reason: reason,
			}
		}
		resp := &ToolResponse{
			ExecutionID:       execID,
			Backend:           s.runtime.Info().Backend,
			ExitCode:          1,
			CleanCompletion:   false,
			Stop:              &stop,
			AdmissionEvidence: memAdm,
			DocumentEvidence:  memDoc,
		}
		s.finalizeResponse(ctx, req, resp, startedAt, memAdm, memDoc)
		return resp, nil
	}

	if req.HTTP.TLS == nil {
		req.HTTP.TLS = s.defaultTLS.Load()
	}
	req.HTTP.EchoScreen = &secretcap.EchoScreen{}
	req.HTTP.DestinationScreener = s.executionScreener(ctx, req.HTTP.EchoScreen)
	if timer := s.httpReadTimer.Load(); timer != nil {
		req.HTTP.NewIdleTimer = *timer
	}
	guestHTTPAdapter := pythonhttp.NewGuestHTTPAdapter(req.HTTP, execID, req.CallID, observer, memAdm, stopLatch)
	httpBridgeFS := NewGuestHTTPBridgeFS(execCtx, guestHTTPAdapter, stopLatch)

	guestCWD := resolveGuestCWD(req.CWD, rootSpecs)
	mounts := buildWorkspaceMounts(overlay, rootSpecs)

	tempHostFS, tempGuestPath, cleanupSharedTemp, err := mountSharedTemp(req)
	if err != nil {
		return nil, err
	}
	defer cleanupSharedTemp()
	if tempHostFS != nil {
		origins, err := followTempFiles(execCtx, filepath.FromSlash(req.TempLayout.SharedTempDir))
		if err != nil {
			return nil, fmt.Errorf("follow the files in the shared temp directory: %w", err)
		}
		tempHostFS.Files = origins
	}

	var stdoutBuf, stderrBuf bytes.Buffer
	inv := pythonruntime.Invocation{
		ExecutionID:   execID,
		Actor:         req.Actor,
		View:          req.View,
		Surface:       req.Surface,
		Mode:          req.Mode,
		Code:          req.Code,
		Script:        req.Script,
		Module:        req.Module,
		CLI:           req.CLI,
		ConsoleEntry:  consoleEntry,
		CWD:           guestCWD,
		Args:          req.Args,
		Env:           req.Env,
		Stdin:         req.Stdin,
		Stdout:        &stdoutBuf,
		Stderr:        &stderrBuf,
		Limits:        limits,
		Mounts:        mounts,
		TempGuestPath: tempGuestPath,
		Observer:      observer,
		StopLatch:     stopLatch,
		ExtraSysMounts: map[string]experimentalsys.FS{
			GuestHTTPBridgeMount: httpBridgeFS,
		},
		HTTPBridgePath: GuestHTTPBridgePath,
	}
	if tempHostFS != nil {
		inv.TempHostFS = tempHostFS
	}
	workspace := s.settledWorkspaceFor(execCtx, req, rootSpecs, overlay, observer, &inv)
	startedAt := s.clock.Now().UTC()
	res, err := func() (*pythonruntime.ExecutionResult, error) {
		defer guestHTTPAdapter.CloseAll()
		return workspace.run(ctx, execCtx, s.runtime, inv)
	}()
	if err != nil {
		return nil, err
	}

	stderrOut := stderrBuf.String()
	if stderrOut == "" && res.GuestStderr != "" {
		stderrOut = res.GuestStderr
	}

	resp := &ToolResponse{
		OutsidePaths:       res.OutsidePaths,
		ExecutionID:        res.ExecutionID,
		Backend:            res.Backend,
		EngineTag:          res.EngineTag,
		ExitCode:           res.ExitCode,
		CleanCompletion:    res.CleanCompletion,
		Stdout:             stdoutBuf.String(),
		Stderr:             stderrOut,
		StdoutCut:          res.StdoutCut,
		StderrCut:          res.StderrCut,
		Stop:               res.Stop,
		ReadRefused:        reads.refused,
		Settlement:         res.Settlement,
		SharedTempChanged:  tempHostFS.Changed(),
		RuntimeDiagnostics: res.Diagnostics,
		Usage:              res.Usage,
		AdmissionEvidence:  memAdm,
		DocumentEvidence:   memDoc,
	}
	resp.Databases = workspace.databases
	applyWorkspaceOutcome(resp, workspace.device)
	stateUnsavedChanges(resp, workspace.device, rootSpecs)
	s.finalizeResponse(ctx, req, resp, startedAt, memAdm, memDoc)
	return resp, nil
}

// applyWorkspaceOutcome projects the invocation's workspace session usage,
// untrusted-output mark, and any latched copy refusal onto ToolResponse.
func applyWorkspaceOutcome(resp *ToolResponse, workspace *workspaceDevice) {
	if resp == nil || workspace == nil {
		return
	}
	resp.Workspace = workspace.session.usage
	resp.Untrusted = workspace.session.copyState.Untrusted()
	resp.UnlistedValues = workspace.session.unlisted
	confirmed := workspace.session.confirmed
	for _, conn := range workspace.session.connections {
		if conn.directCommits {
			confirmed += conn.reader.Result().Confirmed()
		}
	}
	refusals, omittedRefusals, uncertainRefusals := workspace.session.refusals.snapshot()
	resp.DatabaseEffects = DatabaseEffects{
		Refusals:          refusals,
		OmittedRefusals:   omittedRefusals,
		UncertainRefusals: uncertainRefusals,
		Confirmed:         confirmed,
	}
	if ref, refused := workspace.session.copyState.Refused(); refused {
		resp.DatabaseEffects.CopyRefused = ref
		resp.CleanCompletion = false
		if resp.Stop == nil {
			resp.Stop = &pythonruntime.TerminalStop{
				Code:   policycode.CommandRecordsCopyRefused,
				Reason: ref.Error(),
			}
		}
	}
}

// stateUnsavedChanges fails a run whose program ended well but whose file
// changes did not all reach the project, and says so where the program's own
// errors are read. A stop already has its explanation.
func stateUnsavedChanges(resp *ToolResponse, workspace *workspaceDevice, roots []pythondocuments.RootSpec) {
	report := resp.Settlement
	if resp.Stop != nil || resp.ExitCode != 0 || report == nil {
		return
	}
	unsaved, reason := missingChanges(report), ""
	switch {
	case len(unsaved) == 0 && resp.Databases != nil && resp.Databases.Outcome == DatabaseRefused:
		return // no file was at stake; the database gives its own answer
	case report.PartialFailure != nil:
		reason = report.PartialFailure.Error()
		// The operating system's own words, without the host's file steps.
		var errno syscall.Errno
		if errors.As(report.PartialFailure, &errno) {
			reason = errno.Error()
		}
	case workspace == nil || !workspace.unsettled || len(unsaved) == 0:
		return
	}
	saved := make([]pythonruntime.CanonicalTarget, len(report.Published))
	for i, change := range report.Published {
		saved[i] = change.Target
	}
	resp.ExitCode = 1
	if resp.Stderr != "" && !strings.HasSuffix(resp.Stderr, "\n") {
		resp.Stderr += "\n"
	}
	resp.Stderr += pythoncatalog.ChangesNotSaved(changedNames(unsaved, roots), changedNames(saved, roots), reason) + "\n"
}

// missingChanges names every change that is not on disk now: dropped with the
// whole settlement, failed, or still owed. A change that a stop
// left open is not among them.
func missingChanges(report *pythonruntime.SettlementReport) []pythonruntime.CanonicalTarget {
	missing := slices.Clone(report.Discarded)
	for _, failed := range report.Failed {
		if failed.Reason == pythonruntime.FileChangeUnresolved {
			continue
		}
		// A move can write its destination and then fail to remove its source.
		written := failed.Operation == pythonruntime.WorkspaceMove && slices.ContainsFunc(report.Published, func(change pythonruntime.PublishedChange) bool {
			return change.Target == failed.Target
		})
		if !written {
			missing = append(missing, failed.Target)
		}
	}
	return append(missing, report.Waiting...)
}

// changedNames lists changed files as the program can open them: relative in
// its default folder, in full elsewhere. A long list ends with a count.
func changedNames(targets []pythonruntime.CanonicalTarget, roots []pythondocuments.RootSpec) []string {
	const most = 20
	var names []string
	for _, target := range targets {
		name := target.RelPath
		for _, root := range roots {
			if root.ID == target.RootID && root.Branch == target.Branch && !root.Default && root.GuestPath != "" {
				name = path.Join(root.GuestPath, name)
			}
		}
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	if len(names) > most {
		names = append(names[:most:most], fmt.Sprintf("and %d more", len(names)-most))
	}
	return names
}

func (s *Service) newDurableExecutionID() string {
	return uuid.NewString()
}

func resolveGuestCWD(reqCWD string, rootSpecs []pythondocuments.RootSpec) string {
	if strings.HasPrefix(reqCWD, "/") {
		return reqCWD
	}
	var defaultGuestPath string
	for _, rs := range rootSpecs {
		if rs.Default && strings.HasPrefix(rs.GuestPath, "/") {
			defaultGuestPath = rs.GuestPath
			break
		}
	}
	if defaultGuestPath == "" {
		for _, rs := range rootSpecs {
			if strings.HasPrefix(rs.GuestPath, "/") {
				defaultGuestPath = rs.GuestPath
				break
			}
		}
	}
	if defaultGuestPath == "" {
		return ""
	}
	relCWD := strings.Trim(strings.TrimSpace(reqCWD), "/")
	if relCWD == "" || relCWD == "." {
		return defaultGuestPath
	}
	if defaultGuestPath == "/" {
		return "/" + relCWD
	}
	return defaultGuestPath + "/" + relCWD
}

func buildWorkspaceMounts(overlay *pythondocuments.OverlayAdapter, rootSpecs []pythondocuments.RootSpec) []pythonruntime.MountSpec {
	var mounts []pythonruntime.MountSpec
	for _, rs := range rootSpecs {
		if strings.HasPrefix(rs.GuestPath, "/") {
			mounts = append(mounts, pythonruntime.MountSpec{
				GuestPath:   rs.GuestPath,
				Namespace:   pythonruntime.NamespaceWorkspace,
				RootID:      rs.ID,
				Branch:      rs.Branch,
				Adapter:     overlay.ForRoot(rs.ID, rs.Branch),
				ReadOnly:    rs.ReadOnly,
				Materialize: rs.Materialize,
			})
		}
	}
	return mounts
}
