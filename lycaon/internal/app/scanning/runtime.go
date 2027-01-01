package scanning

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/inspector"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/scan/access"
	scancadence "github.com/lycaon/lycaon/internal/scan/cadence"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	scanexecution "github.com/lycaon/lycaon/internal/scan/execution"
	"github.com/lycaon/lycaon/internal/scan/requests"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// SurfaceGate determines whether a root path is subject to scan configurations.
type SurfaceGate interface {
	AppliesPath(ctx context.Context, rootPath string) bool
	PathApplies(ctx context.Context, rootPath string) (bool, error)
	FilterPaths(ctx context.Context, rootPaths []string) []string
}

// Runtime holds the wired scanning infrastructure and cadence services.
type Runtime struct {
	Store       *scan.SQLStore
	Coordinator *scan.CoordinatorImpl
	Cadence     *scancadence.Service
	Closeout    *scan.SecurityCloseoutChecker
	Obligation  *scan.WorkflowObligation
	Guidance    *scan.SessionGuidanceAdapter
	Registry    scan.CodeScannerRegistry
	Runner      *scanexecution.Runner
	Triggers    *scan.TriggerService
	GatesCfg    scancfg.GatesConfig
	Scopes      *sourcescope.Provider
	// Requests stores and starts the scans that agents ask for.
	Requests *requests.Rows
	// ScopeOf is what one call may read of the project's scans.
	ScopeOf func(context.Context, tools.ToolContext) (access.CallerScope, error)
}

// ResourceTracker owns scanning bindings from their allocation through shutdown.
type ResourceTracker interface {
	Track(string, int, func(context.Context) error)
	// TrackInput tracks an observer or a watch of something outside the engine.
	TrackInput(string, int, func(context.Context) error)
}

// ScannerFixtures supplies deterministic scanner inputs for integration fixtures.
type ScannerFixtures struct {
	Registry         scan.CodeScannerRegistry
	AdvisoryDatabase string
}

// Dependencies specifies external inputs required to bootstrap scanning services.
type Dependencies struct {
	Resources             ResourceTracker
	Database              *db.Store
	DataDir               string
	ModuleRoot            string
	Events                *eventoutbox.Outbox
	Publisher             *events.Publisher
	GitMgr                *git.Manager
	Snapshots             *sourcesnapshot.Store
	Settings              *settings.Service
	Projects              project.Registry
	SurfaceGate           SurfaceGate
	EvidenceStore         inspector.EvidenceStore
	SimpleInspector       *inspector.SimpleInspector
	FingerprintScannerKey func() []byte
	ScanIgnores           scan.SecretIgnoreSource
	InjectRenderer        *prompts.InjectRenderer
	Fixtures              ScannerFixtures
	WorkflowRunsGet       func(context.Context, string) (*api.WorkflowRun, error)
	WorkflowRunParams     func(context.Context, string, string, string) (map[string]any, error)
	WorkflowRunEntryID    func(context.Context, string, string) (int64, bool, error)
	OnDelta               func(context.Context, api.CodeScan, scanexecution.DeltaAttribution)
	OnScanDone            func(context.Context, api.CodeScan)
	OnScanCloseout        func(context.Context, api.CodeScan) error
	WorkflowTerminals     func(context.Context, string) error
	BindMovedFiles        func(context.Context, api.CodeScan) error
}

// Build creates the scanning runtime, obligations, cadence, and runner.
func Build(ctx context.Context, deps Dependencies) (*Runtime, error) {
	if deps.WorkflowRunsGet != nil && deps.WorkflowRunEntryID == nil {
		return nil, fmt.Errorf("scanning.Build: WorkflowRunEntryID is required when WorkflowRunsGet is configured")
	}
	gatesCfg := scancfg.DefaultGatesConfig()
	store := scan.NewSQLStore(deps.Database)
	store.SetEventOutbox(deps.Events)
	store.Ignores.SecretIgnores = deps.ScanIgnores

	coord := scan.NewCoordinator(store, deps.GitMgr, deps.Snapshots)
	coord.OnEnded = deps.OnScanDone
	if deps.Settings != nil {
		coord.Settings = deps.Settings.SecurityScanners
	}

	closeout := &scan.SecurityCloseoutChecker{
		Store:    store,
		Evidence: deps.EvidenceStore,
	}
	if deps.Settings != nil {
		closeout.Settings = deps.Settings.SecurityScanners
	}

	obligation := &scan.WorkflowObligation{
		Reads:   store.Reads,
		Passes:  store.FullPasses,
		History: store.Findings,
		Runs:    deps.WorkflowRunsGet,
		Params:  deps.WorkflowRunParams,
		EntryID: deps.WorkflowRunEntryID,
		Projects: func(c context.Context, projectID string) (string, error) {
			p, err := deps.Projects.Get(c, projectID)
			if err != nil {
				return "", err
			}
			return project.PrimaryRootPath(p), nil
		},
	}
	if deps.Settings != nil {
		obligation.Settings = deps.Settings.SecurityScanners
	}

	var appliesPath func(context.Context, string) bool
	var pathApplies func(context.Context, string) (bool, error)
	var filterPaths func(context.Context, []string) []string
	if deps.SurfaceGate != nil {
		appliesPath = deps.SurfaceGate.AppliesPath
		pathApplies = deps.SurfaceGate.PathApplies
		filterPaths = deps.SurfaceGate.FilterPaths
	}

	scopes, err := loadSourceScope(deps.DataDir, appliesPath, deps.Snapshots, deps.Resources)
	if err != nil {
		return nil, err
	}

	runnerCfg := scancfg.DefaultRunnerConfig()
	scannerReg, err := loadScannerRegistry(ctx, deps, runnerCfg.ExecProcessPriority(), pathApplies, store.Series)
	if err != nil {
		return nil, err
	}
	coord.Registry = scannerReg

	scanIngester := &scan.IngesterImpl{
		SecretIgnores:           deps.ScanIgnores,
		Inspector:               deps.SimpleInspector,
		Module:                  scancfg.DefaultModuleConfig(),
		Budget:                  scancfg.NewFindingBudget(gatesCfg.Gates.AgentBudget),
		BlockOn:                 gatesCfg.Gates.BlockOn,
		OverlayRootsApply:       filterPaths,
		RecordWithoutDelegation: true,
	}

	runner := scanexecution.NewRunner(store, scannerReg, scanIngester, runnerCfg, deps.Publisher)
	runner.DataDir = deps.DataDir
	runner.Snapshots = deps.Snapshots
	runner.Coordinator = coord
	if deps.Settings != nil {
		runner.Settings = deps.Settings.SecurityScanners
	}
	runner.OnDelta = deps.OnDelta

	triggers := &scan.TriggerService{
		Coordinator: coord,
		Registry:    scannerReg,
		Gates:       gatesCfg,
	}
	if deps.Settings != nil {
		triggers.Settings = deps.Settings.SecurityScanners
	}

	var cadence *scancadence.Service
	if deps.Settings != nil {
		cadence = scancadence.New(store, coord, scannerReg, deps.Settings.SecurityScanners, gatesCfg, triggers)
		cadence.Ignores.OverlayRootsApply = filterPaths
		cadence.Preempt = runner.Preempt
		cadence.Scopes = scopes
		if deps.Projects != nil {
			cadence.AttachedRoots = attachedProjectRoots(deps.Projects)
		}
		releaseCadence := cadence.ObserveRepochange()
		if deps.Resources != nil {
			deps.Resources.TrackInput("scan-cadence-observer", 22, releaseCadence)
		}
	}

	obligation.Triggers = triggers
	obligation.Full = cadence

	wireTerminalHandlers(runner, cadence, deps)

	scanProvider := scan.NewGuidanceProvider(coord, gatesCfg.Gates.AgentBudget)
	scanProvider.SetInjectRenderer(deps.InjectRenderer)
	guidance := &scan.SessionGuidanceAdapter{
		Provider: scanProvider,
	}

	asked := &requests.Rows{Database: deps.Database, Coordinator: coord, Registry: scannerReg, Full: cadence, Passes: store.FullPasses}
	if deps.Settings != nil {
		asked.Settings = deps.Settings.SecurityScanners
	}

	return &Runtime{
		Store:       store,
		Coordinator: coord,
		Cadence:     cadence,
		Closeout:    closeout,
		Obligation:  obligation,
		Guidance:    guidance,
		Registry:    scannerReg,
		Runner:      runner,
		Triggers:    triggers,
		GatesCfg:    gatesCfg,
		Scopes:      scopes,
		Requests:    asked,
	}, nil
}

const defaultReconcileBindTimeout = 10 * time.Second

func bindRetryContext(parent context.Context, remaining int) (context.Context, context.CancelFunc) {
	budget := defaultReconcileBindTimeout
	if deadline, ok := parent.Deadline(); ok {
		avail := time.Until(deadline)
		if avail > 0 && remaining > 0 {
			slice := avail / time.Duration(remaining+1)
			if slice > 0 && slice < budget {
				budget = slice
			}
		}
	}
	return context.WithTimeout(parent, budget)
}

func wireTerminalHandlers(runner *scanexecution.Runner, cadence *scancadence.Service, deps Dependencies) {
	var pendingBindMu sync.Mutex
	var bindRetryMu sync.Mutex
	// pendingBinds is in-memory only; failed bind retries are lost on restart.
	pendingBinds := make(map[string]api.CodeScan)

	runner.OnTerminal = func(c context.Context, completed api.CodeScan) {
		if cadence != nil {
			cadence.OnTerminal(c, completed)
		}
		if deps.OnScanDone != nil {
			deps.OnScanDone(c, completed)
		}
		if deps.BindMovedFiles != nil {
			if err := deps.BindMovedFiles(c, completed); err != nil {
				slog.WarnContext(c, "bind moved files failed; queued for terminal repair", "scan_id", completed.ID, "err", err)
				pendingBindMu.Lock()
				pendingBinds[completed.ID] = completed
				pendingBindMu.Unlock()
			} else {
				pendingBindMu.Lock()
				delete(pendingBinds, completed.ID)
				pendingBindMu.Unlock()
			}
		}
		if deps.WorkflowTerminals != nil {
			if err := deps.WorkflowTerminals(c, completed.ID); err != nil {
				slog.WarnContext(c, "scan workflow terminal hook failed", "scan_id", completed.ID, "error", err)
			}
		}
		if deps.OnScanCloseout != nil {
			if err := deps.OnScanCloseout(c, completed); err != nil {
				slog.WarnContext(c, "scan closeout hook failed", "scan_id", completed.ID, "error", err)
			}
		}
	}
	runner.ReconcileTerminal = func(c context.Context) error {
		var errs []error
		if deps.BindMovedFiles != nil {
			bindRetryMu.Lock()
			pendingBindMu.Lock()
			ids := make([]string, 0, len(pendingBinds))
			snapshot := make(map[string]api.CodeScan, len(pendingBinds))
			for id, item := range pendingBinds {
				ids = append(ids, id)
				snapshot[id] = item
			}
			pendingBindMu.Unlock()
			sort.Strings(ids)
			for i, id := range ids {
				itemCtx, cancel := bindRetryContext(c, len(ids)-i)
				err := deps.BindMovedFiles(itemCtx, snapshot[id])
				cancel()
				if err != nil {
					errs = append(errs, err)
					continue
				}
				pendingBindMu.Lock()
				delete(pendingBinds, id)
				pendingBindMu.Unlock()
			}
			bindRetryMu.Unlock()
		}
		if deps.WorkflowTerminals != nil {
			if err := deps.WorkflowTerminals(c, ""); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}
}

func attachedProjectRoots(projects project.Registry) func(context.Context) ([]string, error) {
	return func(ctx context.Context) ([]string, error) {
		list, err := projects.List(ctx)
		if err != nil {
			return nil, err
		}
		var roots []string
		for _, p := range list {
			for _, r := range p.Roots {
				if r.Path != "" {
					roots = append(roots, r.Path)
				}
			}
		}
		return roots, nil
	}
}

func loadSourceScope(dataDir string, appliesPath func(context.Context, string) bool, snapshots *sourcesnapshot.Store, resources ResourceTracker) (*sourcescope.Provider, error) {
	cfg, err := sourcescope.LoadConfig(filepath.Join(dataDir, "source-scope.yaml"))
	if err != nil {
		return nil, fmt.Errorf("source scope: %w", err)
	}
	provider, err := sourcescope.NewProvider(cfg, appliesPath)
	if err != nil {
		return nil, fmt.Errorf("source scope: %w", err)
	}
	if snapshots != nil {
		snapshots.SetScopes(provider)
	}
	releaseScopes := sourcecatalog.Process().SetScopes(provider)
	if resources != nil {
		resources.Track("source-catalog-scope", 22, releaseScopes)
	}
	return provider, nil
}
