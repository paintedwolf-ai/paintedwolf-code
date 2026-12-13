// Package portablepython composes the Portable Python vertical production
// path: verified WASI image discovery and compilation (PY02), manifest-backed
// catalog and read-only pip inventory (PY01), per-invocation workspace overlay
// and clean-success settlement (PY03), and admission, host-mediated HTTP, and
// static preview dispatch (PY04).
package portablepython

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythoncatalog"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/pythonhttp"
	"github.com/lycaon/lycaon/internal/pythonnative"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/secretcap"
	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"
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

var defaultProtectedPaths = []string{
	".git/hooks",
	".git/config",
	".git/HEAD",
	".git/refs",
	".ssh",
	".gnupg",
	".aws",
	".kube",
}

// DefaultProtectedPaths returns the workspace paths protected against guest access.
func DefaultProtectedPaths() []string { return slices.Clone(defaultProtectedPaths) }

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
	// ReceiptSink optionally persists durable execution/admission/publication receipts.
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
	jobRegistry     pythonadmission.SessionJobRegistry
	screener        pythonevidence.SecretScreener
	retainedStore   *pythonevidence.RetainedArtifactStore
	streamPort      pythonevidence.RetainedStreamPort
	receiptSink     pythonevidence.ReceiptSink
	receiptStoreMu  sync.RWMutex
	receiptStore    pythonevidence.ReceiptStore
	inlineBudget    int
	httpReadTimer   atomic.Pointer[outboundhttp.IdleTimerFactory]
	defaultTLS      atomic.Pointer[outboundhttp.ClientTLS]
	previewMu       sync.Mutex
	activePreviews  map[string]*pythonadmission.PreviewListener
	previewSessions map[string]*previewSessionState
}

// NewService discovers, loads, and verifies the Portable Python image, compiles

type previewSessionState struct {
	inflight int
	closing  bool
}

const previewLateCleanupTimeout = 5 * time.Second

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
		previewSessions: make(map[string]*previewSessionState),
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

// RetainedStore returns the bounded, secret-screened RetainedArtifactStore
// holding overflow stdout/stderr artifacts.
func (s *Service) RetainedStore() *pythonevidence.RetainedArtifactStore { return s.retainedStore }

// StreamPort returns the durable RetainedStreamPort, if configured.
func (s *Service) StreamPort() pythonevidence.RetainedStreamPort { return s.streamPort }

// ReceiptSink returns the durable ReceiptSink configured on this Service.
func (s *Service) ReceiptSink() pythonevidence.ReceiptSink { return s.receiptSink }

// ReceiptStore returns the durable SQLite Python receipt store configured on this Service.
func (s *Service) ReceiptStore() pythonevidence.ReceiptStore {
	s.receiptStoreMu.RLock()
	defer s.receiptStoreMu.RUnlock()
	return s.receiptStore
}

// SetReceiptStore configures the durable SQLite Python receipt store on this Service.
func (s *Service) SetReceiptStore(store pythonevidence.ReceiptStore) {
	s.receiptStoreMu.Lock()
	s.receiptStore = store
	s.receiptStoreMu.Unlock()
}

// SecretScreener returns the active secret screener used by this Service.
func (s *Service) SecretScreener() pythonevidence.SecretScreener { return s.screener }

// SetHTTPReadTimer supplies the per-response timer used by the native HTTP client.
func (s *Service) SetHTTPReadTimer(f outboundhttp.IdleTimerFactory) { s.httpReadTimer.Store(&f) }

// SetDefaultTLS supplies the roots used by the native client for test receivers.
func (s *Service) SetDefaultTLS(material *outboundhttp.ClientTLS) { s.defaultTLS.Store(material) }

// PackageHelp renders on-demand package discovery help from the verified manifest.
func (s *Service) PackageHelp() string {
	return pythoncatalog.RenderPackageHelp(s.catalogManifest)
}

// Close shuts down the compiled Wasm runtime, stops any active supervised
// preview listeners, and cleans up owned scratch state.
func (s *Service) Close(ctx context.Context) error {
	s.previewMu.Lock()
	previews := make([]*pythonadmission.PreviewListener, 0, len(s.activePreviews))
	for id, pl := range s.activePreviews {
		previews = append(previews, pl)
		delete(s.activePreviews, id)
	}
	s.previewMu.Unlock()
	for _, pl := range previews {
		_ = pl.Stop(ctx)
	}
	var err error
	if s.runtime != nil {
		err = s.runtime.Close(ctx)
	}
	if s.ownedScratch != "" {
		_ = os.RemoveAll(s.ownedScratch)
	}
	return err
}

// ActivePreviewJobs returns snapshots of all currently active supervised
// preview listeners owned by this Service.
func (s *Service) ActivePreviewJobs() []pythonadmission.PreviewListenerRecord {
	if s == nil {
		return nil
	}
	s.previewMu.Lock()
	defer s.previewMu.Unlock()
	out := make([]pythonadmission.PreviewListenerRecord, 0, len(s.activePreviews))
	for id, pl := range s.activePreviews {
		if !pl.Active() {
			delete(s.activePreviews, id)
			continue
		}
		out = append(out, pl.Record())
	}
	return out
}

// ActivePreviewJobsForSession returns snapshots of active supervised preview
// listeners owned by sessionID. Empty sessionID returns nil (fail-closed).
func (s *Service) ActivePreviewJobsForSession(sessionID string) []pythonadmission.PreviewListenerRecord {
	sessionID = strings.TrimSpace(sessionID)
	if s == nil || sessionID == "" {
		return nil
	}
	s.previewMu.Lock()
	defer s.previewMu.Unlock()
	var out []pythonadmission.PreviewListenerRecord
	for id, pl := range s.activePreviews {
		if !pl.Active() {
			delete(s.activePreviews, id)
			continue
		}
		rec := pl.Record()
		if rec.SessionID == sessionID {
			out = append(out, rec)
		}
	}
	return out
}

// StopPreviewJob stops a supervised preview listener by its JobID and
// unregisters it from the session job registry.
func (s *Service) StopPreviewJob(ctx context.Context, jobID string) error {
	if s == nil {
		return errors.New("portable python service is not initialized")
	}
	s.previewMu.Lock()
	pl, ok := s.activePreviews[jobID]
	if ok {
		delete(s.activePreviews, jobID)
	}
	s.previewMu.Unlock()
	if !ok || pl == nil {
		return fmt.Errorf("preview job %q not found", jobID)
	}
	return pl.Stop(ctx)
}

// StopPreviewJobForSession stops a supervised preview listener only when it is
// owned by sessionID; mismatched or empty sessionID fails closed without
// stopping or removing another session's listener.
func (s *Service) StopPreviewJobForSession(ctx context.Context, sessionID, jobID string) error {
	sessionID = strings.TrimSpace(sessionID)
	jobID = strings.TrimSpace(jobID)
	if s == nil {
		return fmt.Errorf("%w: portable python service is not initialized", pythonadmission.ErrPreviewJobNotFound)
	}
	if sessionID == "" || jobID == "" {
		return fmt.Errorf("%w: %q", pythonadmission.ErrPreviewJobNotFound, jobID)
	}
	s.previewMu.Lock()
	pl, ok := s.activePreviews[jobID]
	if !ok || pl == nil || pl.Record().SessionID != sessionID {
		s.previewMu.Unlock()
		return fmt.Errorf("%w: %q", pythonadmission.ErrPreviewJobNotFound, jobID)
	}
	if err := ctx.Err(); err != nil {
		s.previewMu.Unlock()
		return err
	}
	delete(s.activePreviews, jobID)
	s.previewMu.Unlock()
	return pl.Stop(ctx)
}

// StopSessionPreviewJobs stops all active supervised preview listeners owned
// by sessionID (used during session disposal/teardown) and marks any in-flight
// preview registration for sessionID as closing so it stops immediately and
// cleans up its tracking entry once drained.
func (s *Service) StopSessionPreviewJobs(ctx context.Context, sessionID string) error {
	sessionID = strings.TrimSpace(sessionID)
	if s == nil || sessionID == "" {
		return nil
	}
	s.previewMu.Lock()
	if st := s.previewSessions[sessionID]; st != nil && st.inflight > 0 {
		st.closing = true
	} else {
		delete(s.previewSessions, sessionID)
	}
	var owned []*pythonadmission.PreviewListener
	for id, pl := range s.activePreviews {
		if pl == nil || !pl.Active() {
			delete(s.activePreviews, id)
			continue
		}
		if pl.Record().SessionID == sessionID {
			delete(s.activePreviews, id)
			owned = append(owned, pl)
		}
	}
	s.previewMu.Unlock()
	var firstErr error
	for _, pl := range owned {
		if err := pl.Stop(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// AdmissionOptions configures optional per-invocation admission and evidence
// overrides for one ToolRequest.
type AdmissionOptions struct {
	AllowedRoots      []string
	ProtectedPaths    []string
	JobRegistry       pythonadmission.SessionJobRegistry
	AdmissionEvidence pythonadmission.EvidenceSink
	DocumentEvidence  pythondocuments.EvidenceSink
}

// StageStreams carries optional live command stage byte sinks separate from
// screened model-facing previews and retained artifacts.
type StageStreams struct {
	Stdout io.Writer
	Stderr io.Writer
}

// StageAttribution identifies the enclosing command program and stage when
// Portable Python runs inside a command stage.
type StageAttribution struct {
	ProgramID        string
	StageExecutionID string
	InterpreterFlags []string
}

// ToolRequest configures one invocation of Service.ExecuteTool.
type ToolRequest struct {
	// RawArgs, when non-nil, is validated via pythoncatalog.ValidateDirectToolArgs
	// and populates Mode, Code, Script, Module, CWD, and Args.
	RawArgs map[string]any

	ExecutionID        string
	CallID             string
	Stage              StageAttribution
	SessionID          string
	CheckoutID         string
	Actor              string
	View               string
	Surface            string
	InitiatingTool     string
	ReadOnly           bool
	ManagedRequestHelp bool

	Mode         pythonruntime.ExecutionMode
	Code         string
	Script       string
	Module       string
	CLI          string
	consoleEntry string
	CWD          string
	Args         []string
	Env          map[string]string
	Stdin        io.Reader
	StageStreams StageStreams

	// Workspace backing: supply either Store (+ RootSpecs) or Roots (+ optional Editor / MutationDoor).
	Store        pythondocuments.DocumentStore
	RootSpecs    []pythondocuments.RootSpec
	Roots        []pythondocuments.HostRootConfig
	Editor       pythondocuments.EditorBridge
	MutationDoor pythondocuments.MutationDoor

	// Admission & authority configuration.
	AllowedEffects *pythonadmission.AllowedEffects
	Policy         pythonadmission.PolicyEvaluator
	Admission      AdmissionOptions

	// Host-mediated HTTP configuration for requests.Session.
	HTTP pythonhttp.HTTPAuthority

	Limits            pythonruntime.ResourceLimits
	InlineBudgetBytes int
}

// ToolResponse carries the complete trusted host outcome of ExecuteTool.
type ToolResponse struct {
	UnresolvedPlaces         []pythonruntime.ReferencePlace           `json:"-"`
	ExecutionID              string                                   `json:"execution_id"`
	Backend                  pythonruntime.BackendKind                `json:"backend,omitempty"`
	EngineTag                string                                   `json:"engine_tag,omitempty"`
	RuntimeImageID           string                                   `json:"runtime_image_id,omitempty"`
	ExitCode                 int                                      `json:"exit_code"`
	CleanCompletion          bool                                     `json:"clean_completion"`
	Stdout                   string                                   `json:"stdout,omitempty"`
	Stderr                   string                                   `json:"stderr,omitempty"`
	InlineBudgetBytes        int                                      `json:"inline_budget_bytes,omitempty"`
	StdoutTruncated          bool                                     `json:"stdout_truncated,omitempty"`
	StderrTruncated          bool                                     `json:"stderr_truncated,omitempty"`
	RetainedStdoutArtifactID string                                   `json:"retained_stdout_artifact_id,omitempty"`
	RetainedStderrArtifactID string                                   `json:"retained_stderr_artifact_id,omitempty"`
	RedactedCount            int                                      `json:"redacted_count,omitempty"`
	Stop                     *pythonruntime.TerminalStop              `json:"stop,omitempty"`
	Settlement               *pythonruntime.SettlementReport          `json:"settlement,omitempty"`
	PreviewRecord            *pythonadmission.PreviewListenerRecord   `json:"preview,omitempty"`
	Diagnostic               *pythoncatalog.Diagnostic                `json:"diagnostic,omitempty"`
	RuntimeDiagnostics       []string                                 `json:"runtime_diagnostics,omitempty"`
	Usage                    pythonruntime.ResourceUsage              `json:"usage"`
	EvidenceSummary          *pythonevidence.PythonActivityProjection `json:"evidence_summary,omitempty"`
	ReceiptID                string                                   `json:"-"`
	StageStdoutUsed          bool                                     `json:"-"`
	StageStderrUsed          bool                                     `json:"-"`
	StageStdoutDelivered     bool                                     `json:"-"`
	StageStderrDelivered     bool                                     `json:"-"`
	StageStdoutErr           error                                    `json:"-"`
	StageStderrErr           error                                    `json:"-"`
	Preview                  *pythonadmission.PreviewListener         `json:"-"`
	AdmissionEvidence        *pythonadmission.MemoryEvidenceStore     `json:"-"`
	DocumentEvidence         *pythondocuments.EvidenceLog             `json:"-"`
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
	if req.Mode == pythonruntime.ModeModule && strings.TrimSpace(req.Module) == "pip" {
		resp, err := s.executePipModule(execID, req.Args, req.ManagedRequestHelp)
		if err == nil {
			deliverFastPathStreams(req, resp)
		}
		return resp, err
	}
	if req.Mode == pythonruntime.ModeModule && strings.TrimSpace(req.Module) == "portablepython.help" {
		var help string
		if len(req.Args) == 0 {
			help = s.PackageHelp()
		} else {
			help = pythoncatalog.RenderTargetedHelp(s.catalogManifest, strings.Join(req.Args, " "), req.ManagedRequestHelp)
		}
		resp := &ToolResponse{
			ExecutionID:     execID,
			RuntimeImageID:  s.catalogManifest.ImageID,
			ExitCode:        0,
			CleanCompletion: true,
			Stdout:          help,
		}
		deliverFastPathStreams(req, resp)
		return resp, nil
	}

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
			return &ToolResponse{ExecutionID: execID, ExitCode: 1, Diagnostic: diagnostic, Stderr: diagnostic.Format(), Stop: &pythonruntime.TerminalStop{Code: "COMMAND_OPERAND_INVALID", Reason: diagnostic.Message}}, nil
		}
		req.consoleEntry = entry
	}
	return s.executeToolInvocation(ctx, req, execID)
}

func (s *Service) executeToolInvocation(ctx context.Context, req ToolRequest, execID string) (*ToolResponse, error) {
	var memAdm *pythonadmission.MemoryEvidenceStore
	admEvidence := req.Admission.AdmissionEvidence
	if admEvidence == nil {
		memAdm = pythonadmission.NewMemoryEvidenceStore()
		admEvidence = memAdm
	}
	var memDoc *pythondocuments.EvidenceLog
	docEvidence := req.Admission.DocumentEvidence
	if docEvidence == nil {
		memDoc = pythondocuments.NewEvidenceLog()
		docEvidence = memDoc
	}

	// Apply production default limits whenever any limit field is unset.
	// When streaming to a command stage sink with no explicit MaxOutputBytes,
	// let that stage stream's throughput budget govern it while still bounding
	// any unattached buffered stream independently at DefaultMaxOutputBytes.
	streamingStage := req.StageStreams.Stdout != nil || req.StageStreams.Stderr != nil
	explicitOutputLimit := req.Limits.MaxOutputBytes
	limits := applyDefaultLimits(req.Limits)
	if streamingStage && explicitOutputLimit <= 0 {
		limits.MaxOutputBytes = 0
	}

	// Build per-invocation WorkspaceAdapter (PY03 OverlayAdapter).
	store, rootSpecs := buildDocumentStore(req)
	overlay := pythondocuments.NewOverlayAdapter(pythondocuments.OverlayConfig{
		ExecutionID: execID,
		Store:       store,
		Roots:       rootSpecs,
		CWD:         req.CWD,
		Evidence:    docEvidence,
		Now:         s.clock.Now,
	})

	execCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopLatch := pythonruntime.NewStopLatch(cancel)

	protectedPaths := mergeProtectedPaths(defaultProtectedPaths, req.Admission.ProtectedPaths)
	observer := pythonadmission.NewAdmissionObserver(pythonadmission.ObserverConfig{
		ExecutionID:    execID,
		CallID:         req.CallID,
		Actor:          req.Actor,
		View:           req.View,
		Surface:        req.Surface,
		ReadOnly:       req.ReadOnly,
		AllowedEffects: req.AllowedEffects,
		AllowedRoots:   req.Admission.AllowedRoots,
		ProtectedPaths: protectedPaths,
		MaxHostWork:    limits.MaxHostWork,
		StopLatch:      stopLatch,
		Clock:          s.clock,
		Policy:         req.Policy,
		Evidence:       admEvidence,
	})

	if req.Mode == pythonruntime.ModeModule && strings.TrimSpace(req.Module) == "http.server" {
		selected, _ := pythonadmission.CheckStdlibHTTPServerSelected(execCtx, overlay, req.CWD)
		if selected {
			startedAt := s.clock.Now().UTC()
			resp, err := s.executePreview(execCtx, req, execID, overlay, observer, stopLatch, admEvidence, memAdm, memDoc)
			if err == nil {
				s.finalizeResponse(ctx, req, resp, startedAt, memAdm, memDoc)
			}
			return resp, err
		}
	}

	if req.HTTP.TLS == nil {
		req.HTTP.TLS = s.defaultTLS.Load()
	}
	req.HTTP.EchoScreen = &secretcap.EchoScreen{}
	req.HTTP.DestinationScreener = s.executionScreener(ctx, req)
	if timer := s.httpReadTimer.Load(); timer != nil {
		req.HTTP.NewIdleTimer = *timer
	}
	guestHTTPAdapter := pythonhttp.NewGuestHTTPAdapter(req.HTTP, execID, req.CallID, observer, admEvidence, stopLatch)
	httpBridgeFS := NewGuestHTTPBridgeFS(execCtx, guestHTTPAdapter, stopLatch)

	guestCWD := pythonruntime.DefaultGuestWorkspaceMount
	if relCWD := strings.Trim(strings.TrimSpace(req.CWD), "/"); relCWD != "" && relCWD != "." {
		guestCWD = pythonruntime.DefaultGuestWorkspaceMount + "/" + relCWD
	}

	streams := s.prepareInvocationStreams(req, streamingStage, explicitOutputLimit, stopLatch)
	inv := pythonruntime.Invocation{
		ExecutionID:      execID,
		Actor:            req.Actor,
		View:             req.View,
		InterpreterFlags: append([]string(nil), req.Stage.InterpreterFlags...),
		Surface:          req.Surface,
		Mode:             req.Mode,
		Code:             req.Code,
		Script:           req.Script,
		Module:           req.Module,
		CLI:              req.CLI,
		ConsoleEntry:     req.consoleEntry,
		CWD:              guestCWD,
		Args:             req.Args,
		Env:              req.Env,
		Stdin:            req.Stdin,
		Stdout:           streams.stdout,
		Stderr:           streams.stderr,
		Limits:           limits,
		Workspace:        overlay,
		Observer:         observer,
		StopLatch:        stopLatch,
		ExtraSysMounts: map[string]experimentalsys.FS{
			GuestHTTPBridgeMount: httpBridgeFS,
		},
		HTTPBridgePath: GuestHTTPBridgePath,
	}
	startedAt := s.clock.Now().UTC()
	res, err := func() (*pythonruntime.ExecutionResult, error) {
		defer guestHTTPAdapter.CloseAll()
		return s.runtime.Execute(execCtx, inv)
	}()
	if err != nil {
		return nil, err
	}

	stdoutOut, stderrOut, redactedPre := streams.collect(res.GuestStderr)
	resp := &ToolResponse{
		ExecutionID:          res.ExecutionID,
		Backend:              res.Backend,
		EngineTag:            res.EngineTag,
		RuntimeImageID:       s.runtimeManifest.ImageID,
		ExitCode:             res.ExitCode,
		CleanCompletion:      res.CleanCompletion,
		Stdout:               stdoutOut,
		Stderr:               stderrOut,
		RedactedCount:        redactedPre,
		StdoutTruncated:      streams.stdoutStage.Truncated(),
		StderrTruncated:      streams.stderrStage.Truncated(),
		StageStdoutUsed:      streams.stdoutStage.Used(),
		StageStderrUsed:      streams.stderrStage.Used(),
		StageStdoutDelivered: streams.stdoutStage.Delivered(),
		StageStderrDelivered: streams.stderrStage.Delivered(),
		StageStdoutErr:       streams.stdoutStage.SinkErr(),
		StageStderrErr:       streams.stderrStage.SinkErr(),
		Stop:                 res.Stop,
		Settlement:           res.Settlement,
		RuntimeDiagnostics:   res.Diagnostics,
		Usage:                res.Usage,
		AdmissionEvidence:    memAdm,
		DocumentEvidence:     memDoc,
	}
	s.finalizeResponse(ctx, req, resp, startedAt, memAdm, memDoc)
	return resp, nil
}

type invocationStreams struct {
	stdout, stderr           io.Writer
	stdoutBuf, stderrBuf     *bytes.Buffer
	stdoutStage, stderrStage *stageStreamWriter
}

func (s *Service) prepareInvocationStreams(
	req ToolRequest,
	streamingStage bool,
	explicitOutputLimit int64,
	stopLatch *pythonruntime.StopLatch,
) invocationStreams {
	inlineBudget := req.InlineBudgetBytes
	if inlineBudget <= 0 {
		inlineBudget = s.inlineBudget
	}
	if inlineBudget <= 0 {
		inlineBudget = DefaultInlineBudgetBytes
	}
	retentionLimit := DefaultRetainedCaptureBytes
	if s.retainedStore != nil {
		if maxBytes := int(s.retainedStore.MaxArtifactBytes()); maxBytes > 0 {
			retentionLimit = maxBytes
		}
	}
	if retentionLimit < inlineBudget {
		retentionLimit = inlineBudget
	}
	out := invocationStreams{
		stdoutBuf: new(bytes.Buffer),
		stderrBuf: new(bytes.Buffer),
	}
	out.stdout = out.stdoutBuf
	out.stderr = out.stderrBuf
	if req.StageStreams.Stdout != nil {
		out.stdoutStage = newStageStreamWriter(req.StageStreams.Stdout, retentionLimit, req.HTTP.DestinationScreener)
		out.stdout = out.stdoutStage
	} else if streamingStage && explicitOutputLimit <= 0 {
		out.stdout = pythonruntime.NewSealedWriter(out.stdoutBuf, stopLatch, DefaultMaxOutputBytes)
	}
	if req.StageStreams.Stderr != nil {
		out.stderrStage = newStageStreamWriter(req.StageStreams.Stderr, retentionLimit, req.HTTP.DestinationScreener)
		out.stderr = out.stderrStage
	} else if streamingStage && explicitOutputLimit <= 0 {
		out.stderr = pythonruntime.NewSealedWriter(out.stderrBuf, stopLatch, DefaultMaxOutputBytes)
	}
	return out
}

func (st *invocationStreams) collect(guestStderr string) (string, string, int) {
	stdoutOut := st.stdoutBuf.String()
	redactedPre := 0
	if st.stdoutStage != nil {
		st.stdoutStage.Finish()
		stdoutOut = st.stdoutStage.PreviewString()
		redactedPre += st.stdoutStage.RedactedCount()
	}
	stderrOut := st.stderrBuf.String()
	if st.stderrStage != nil {
		st.stderrStage.Finish()
		stderrOut = st.stderrStage.PreviewString()
		redactedPre += st.stderrStage.RedactedCount()
	}
	if stderrOut == "" && guestStderr != "" {
		stderrOut = guestStderr
	}
	return stdoutOut, stderrOut, redactedPre
}

func (s *Service) beginPreviewRegistration(sessionID string) bool {
	if sessionID == "" {
		return true
	}
	s.previewMu.Lock()
	defer s.previewMu.Unlock()
	if s.previewSessions == nil {
		s.previewSessions = make(map[string]*previewSessionState)
	}
	st := s.previewSessions[sessionID]
	if st != nil && st.closing {
		return false
	}
	if st == nil {
		st = &previewSessionState{}
		s.previewSessions[sessionID] = st
	}
	st.inflight++
	return true
}

func (s *Service) finishPreviewRegistration(sessionID string, pl *pythonadmission.PreviewListener) bool {
	s.previewMu.Lock()
	defer s.previewMu.Unlock()
	closing := false
	if sessionID != "" {
		if st := s.previewSessions[sessionID]; st != nil {
			closing = st.closing
			st.inflight--
			if st.inflight <= 0 {
				delete(s.previewSessions, sessionID)
			}
		}
	}
	if closing || pl == nil {
		return !closing
	}
	if s.activePreviews == nil {
		s.activePreviews = make(map[string]*pythonadmission.PreviewListener)
	}
	s.activePreviews[pl.JobID()] = pl
	return true
}

func (s *Service) executePreview(
	ctx context.Context,
	req ToolRequest,
	execID string,
	overlay *pythondocuments.OverlayAdapter,
	observer *pythonadmission.AdmissionObserver,
	stopLatch *pythonruntime.StopLatch,
	admEvidence pythonadmission.EvidenceSink,
	memAdm *pythonadmission.MemoryEvidenceStore,
	memDoc *pythondocuments.EvidenceLog,
) (*ToolResponse, error) {
	sessionID := strings.TrimSpace(req.SessionID)
	if !s.beginPreviewRegistration(sessionID) {
		err := fmt.Errorf("session %q is closing", sessionID)
		return &ToolResponse{
			ExecutionID:       execID,
			ExitCode:          1,
			CleanCompletion:   false,
			Stderr:            err.Error() + "\n",
			AdmissionEvidence: memAdm,
			DocumentEvidence:  memDoc,
		}, err
	}
	jobReg := req.Admission.JobRegistry
	if jobReg == nil {
		jobReg = s.jobRegistry
	}
	pl, err := pythonadmission.StartPreviewListener(ctx, pythonadmission.PreviewConfig{
		ExecutionID: execID,
		SessionID:   sessionID,
		CallID:      req.CallID,
		CWD:         req.CWD,
		Args:        req.Args,
		Workspace:   overlay,
		Observer:    observer,
		JobRegistry: jobReg,
		StopLatch:   stopLatch,
		Clock:       s.clock,
		Evidence:    admEvidence,
	})
	if err != nil {
		_ = s.finishPreviewRegistration(sessionID, nil)
		return &ToolResponse{
			ExecutionID:       execID,
			ExitCode:          1,
			CleanCompletion:   false,
			Stderr:            err.Error() + "\n",
			Stop:              stopLatch.Stop(),
			AdmissionEvidence: memAdm,
			DocumentEvidence:  memDoc,
		}, err
	}
	rec := pl.Record()
	if !s.finishPreviewRegistration(sessionID, pl) {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), previewLateCleanupTimeout)
		_ = pl.Stop(stopCtx)
		cancel()
		err := fmt.Errorf("session %q disposed during preview startup", sessionID)
		return &ToolResponse{
			ExecutionID:       execID,
			ExitCode:          1,
			CleanCompletion:   false,
			Stderr:            err.Error() + "\n",
			AdmissionEvidence: memAdm,
			DocumentEvidence:  memDoc,
		}, err
	}
	resp := &ToolResponse{
		ExecutionID:       execID,
		RuntimeImageID:    s.catalogManifest.ImageID,
		ExitCode:          0,
		CleanCompletion:   true,
		Stdout:            fmt.Sprintf("Serving preview %s on http://%s (directory: %s)\n", rec.JobID, rec.Address, rec.Directory),
		Preview:           pl,
		PreviewRecord:     &rec,
		AdmissionEvidence: memAdm,
		DocumentEvidence:  memDoc,
	}
	return resp, nil
}

func (s *Service) newDurableExecutionID() string {
	return uuid.NewString()
}

func applyDefaultLimits(in pythonruntime.ResourceLimits) pythonruntime.ResourceLimits {
	out := in
	if out.Timeout <= 0 {
		out.Timeout = defaultExecutionTimeout
	}
	if out.MaxMemoryPages == 0 {
		out.MaxMemoryPages = DefaultMaxMemoryPages
	}
	if out.MaxGuestWork == 0 {
		out.MaxGuestWork = DefaultMaxGuestWork
	}
	if out.MaxHostWork == 0 {
		out.MaxHostWork = DefaultMaxHostWork
	}
	if out.MaxOutputBytes <= 0 {
		out.MaxOutputBytes = DefaultMaxOutputBytes
	}
	if out.MaxStagedBytes <= 0 {
		out.MaxStagedBytes = DefaultMaxStagedBytes
	}
	return out
}

func mergeProtectedPaths(defaults, extra []string) []string {
	seen := make(map[string]struct{}, len(defaults)+len(extra))
	out := make([]string, 0, len(defaults)+len(extra))
	for _, p := range defaults {
		if p == "" {
			continue
		}
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	for _, p := range extra {
		if p == "" {
			continue
		}
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	return out
}

func (s *Service) executePipModule(execID string, args []string, managedRequestHelp bool) (*ToolResponse, error) {
	if len(args) > 0 && (args[0] == "help" || args[0] == "-h" || args[0] == "--help") {
		return &ToolResponse{
			ExecutionID:     execID,
			ExitCode:        0,
			CleanCompletion: true,
			Stdout:          s.PackageHelp(),
		}, nil
	}
	pipRes, err := pythoncatalog.ExecuteReadOnlyPip(s.catalogManifest, args, managedRequestHelp)
	if err != nil {
		return nil, err
	}
	return &ToolResponse{
		ExecutionID:     execID,
		ExitCode:        pipRes.ExitStatus,
		CleanCompletion: pipRes.ExitStatus == 0,
		Stdout:          pipRes.Stdout,
		Stderr:          pipRes.Stderr,
		Diagnostic:      pipRes.Diagnostic,
	}, nil
}

func buildDocumentStore(req ToolRequest) (pythondocuments.DocumentStore, []pythondocuments.RootSpec) {
	if req.Store != nil {
		return req.Store, req.RootSpecs
	}
	if len(req.Roots) == 0 {
		mem := pythondocuments.NewMemoryDocumentStore()
		specs := req.RootSpecs
		if len(specs) == 0 {
			specs = []pythondocuments.RootSpec{{
				ID:       "default",
				Label:    "workspace",
				Default:  true,
				ReadOnly: req.ReadOnly,
			}}
		}
		return mem, specs
	}
	// Fail closed: never construct a parallel disk/fseffect write path here.
	// Callers must inject Painted Wolf's single apply-and-record MutationDoor
	// (e.g. native.NewPythonMutationDoor). When MutationDoor is nil,
	// HostDocumentStore allows reads and rejects any workspace write with
	// pythondocuments.ErrMutationDoorUnavailable.
	store := pythondocuments.NewHostDocumentStore(req.Roots, req.Editor, req.MutationDoor)
	specs := req.RootSpecs
	if len(specs) == 0 {
		specs = make([]pythondocuments.RootSpec, 0, len(req.Roots))
		for i, r := range req.Roots {
			id := r.ID
			if id == "" {
				id = "default"
			}
			specs = append(specs, pythondocuments.RootSpec{
				ID:       id,
				Label:    id,
				Branch:   r.Branch,
				Default:  i == 0,
				ReadOnly: r.ReadOnly,
			})
		}
	}
	return store, specs
}

func catalogModeToRuntimeMode(m pythoncatalog.ExecutionMode) pythonruntime.ExecutionMode {
	switch m {
	case pythoncatalog.ModeCode:
		return pythonruntime.ModeCode
	case pythoncatalog.ModeScript:
		return pythonruntime.ModeScript
	case pythoncatalog.ModeModule:
		return pythonruntime.ModeModule
	case pythoncatalog.ModeStdin:
		return pythonruntime.ModeStdin
	default:
		return pythonruntime.ExecutionMode(m)
	}
}
