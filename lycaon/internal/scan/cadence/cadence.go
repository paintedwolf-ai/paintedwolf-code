package cadence

import (
	"context"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
)

// Service schedules proactive scans for immutable source generations.
type Service struct {
	Ignores     *IgnoreService
	series      *scanbase.SeriesStore
	fullPasses  *scanbase.FullPassStore
	reads       *scanbase.ReadStore
	runs        *scanbase.RunStore
	findings    *scanbase.FindingStore
	Coordinator scanbase.ScanCoordinator
	Registry    scanbase.CodeScannerRegistry
	Settings    *settings.SecurityScannersStore
	Gates       scancfg.GatesConfig
	Triggers    *scanbase.TriggerService
	Now         func() time.Time
	// Scopes filters writes to admitted paths; nil uses the excludes floor.
	Scopes sourcesnapshot.ScopeProvider
	// Preempt stops a scan a full pass makes redundant; nil leaves it to finish.
	Preempt func(ctx context.Context, scanID, reason string)
	// ReportEnded tells the sessions bound to a scan that it has ended, if it has.
	ReportEnded func(ctx context.Context, scanID string)
	// RootIdentity resolves the logical root ID and incarnation for (projectID,
	// canonicalPath). When projectID is empty and multiple projects share
	// canonicalPath, implementations return false. An error means that the
	// projects could not be read.
	RootIdentity func(ctx context.Context, projectID, canonicalPath string) (scanbase.RequiredRoot, bool, error)
	// RootVisible reports whether sessionID is authorized to read rootID's scan
	// results. Without it no session sees a root. An error means that this could
	// not be read; nothing is stored for the session then.
	RootVisible func(ctx context.Context, sessionID, rootID string) (bool, error)
	// ProofPersistHook is an optional fault-injection / observation hook called
	// before persisting a durable PassRootProof.
	ProofPersistHook func(ctx context.Context, proof scanbase.PassRootProof) error
	// AttachedRoots returns currently attached project root paths so selection
	// changes and startup resume still reach folders whose rows were retired.
	AttachedRoots func(context.Context) ([]string, error)

	mu           sync.Mutex
	roots        rootTracker
	resumed      bool
	missingRoots map[string]struct{}
}

func New(store *scanbase.SQLStore, coord scanbase.ScanCoordinator, registry scanbase.CodeScannerRegistry, settingsStore *settings.SecurityScannersStore, gates scancfg.GatesConfig, triggers *scanbase.TriggerService) *Service {
	service := &Service{
		Coordinator: coord,
		Registry:    registry,
		Settings:    settingsStore,
		Gates:       gates,
		Triggers:    triggers,
	}
	if store != nil {
		service.series = store.Series
		service.fullPasses = store.FullPasses
		service.reads = store.Reads
		service.runs = store.Runs
		service.findings = store.Findings
		service.Ignores = &IgnoreService{Store: store.Ignores}
	}
	return service
}

func nowUTC(c *Service) time.Time {
	if c != nil && c.Now != nil {
		return c.Now().UTC()
	}
	return time.Now().UTC()
}

func cadenceCfg(c *Service) scancfg.CadenceConfig {
	if c == nil {
		return scancfg.CadenceConfig{}
	}
	return c.Gates.Gates.Cadence
}

func configured(c *Service) bool {
	return c != nil && c.series != nil && c.Coordinator != nil && c.Registry != nil
}

func securityOn(c *Service) bool {
	return c != nil && (c.Settings == nil || c.Settings.Effective().Enabled)
}

// BaselineRoot records a baseline for automatic scans of subsequent changes.
func (c *Service) BaselineRoot(ctx context.Context, projectDir string) error {
	if !configured(c) || !securityOn(c) {
		return nil
	}
	canonical, err := scanbase.CanonicalPath(projectDir)
	if err != nil {
		return err
	}
	c.mu.Lock()
	series, err := keepStoredWhenUnread(seriesPlanner{c: c}.syncLocked(ctx, canonical))
	c.mu.Unlock()
	if err != nil || len(series) == 0 {
		return err
	}
	_, failures := (rootDispatcher{c: c}).dispatchRoot(ctx, canonical)
	var transient []dispatchFailure
	for _, failure := range failures {
		if !failure.ConfigFault {
			transient = append(transient, failure)
		}
	}
	if len(transient) > 0 {
		return formatDispatchFailures(transient)
	}
	return nil
}

// ApplySelection matches every root's schedule to a selection that has changed.
func (c *Service) ApplySelection(ctx context.Context) error {
	if !configured(c) || !securityOn(c) {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return seriesPlanner{c: c}.reconcileSelectionLocked(ctx, false)
}

func (c *Service) NoteWrites(ctx context.Context, projectDir string, paths []string) error {
	if !configured(c) || !securityOn(c) {
		return nil
	}
	canonical, err := scanbase.CanonicalPath(projectDir)
	if err != nil {
		return err
	}
	planner := seriesPlanner{c: c}
	// Filter large path batches before taking the lock.
	changed, wholeTree, err := planner.scopedLandedPaths(ctx, canonical, paths)
	if err != nil {
		return err
	}
	if len(changed) == 0 && !wholeTree {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	series, err := keepStoredWhenUnread(planner.syncLocked(ctx, canonical))
	if err != nil {
		return err
	}
	cfg := cadenceCfg(c)
	now := nowUTC(c)
	updated := make([]*scanbase.SeriesRow, 0, len(series))
	for i := range series {
		row := &series[i]
		if wholeTree {
			planner.planWholeTree(row, now, cfg.RefreshSettle())
		} else {
			planner.planPaths(row, changed, now, cfg.WriteBurstSettle())
		}
		updated = append(updated, row)
	}
	return planner.storeLocked(ctx, updated...)
}

func (c *Service) NoteTree(ctx context.Context, projectDir string, fileCount int) error {
	if !configured(c) || !securityOn(c) {
		return nil
	}
	canonical, err := scanbase.CanonicalPath(projectDir)
	if err != nil {
		return err
	}
	planner := seriesPlanner{c: c}
	c.mu.Lock()
	defer c.mu.Unlock()
	series, err := keepStoredWhenUnread(planner.syncLocked(ctx, canonical))
	if err != nil {
		return err
	}
	cfg := cadenceCfg(c)
	now := nowUTC(c)
	updated := make([]*scanbase.SeriesRow, 0, len(series))
	for i := range series {
		row := &series[i]
		previous := row.LastFileCount
		row.LastFileCount = fileCount
		// The first file count establishes the drift baseline.
		if fileCount > 0 && previous > 0 && drifted(absInt(fileCount-previous), previous, cfg) {
			planner.planRefresh(row, now, cfg.RefreshSettle())
		}
		updated = append(updated, row)
	}
	return planner.storeLocked(ctx, updated...)
}

func (c *Service) Tick(ctx context.Context) {
	if !configured(c) || !securityOn(c) {
		return
	}
	dispatcher := rootDispatcher{c: c}
	for _, root := range dispatcher.dueRoots(ctx) {
		dispatcher.dispatchRoot(ctx, root)
	}
	c.reconcileOwedProofs(ctx)
}

func drifted(delta, baseline int, cfg scancfg.CadenceConfig) bool {
	if delta <= 0 {
		return false
	}
	minPaths := cfg.DriftMinPaths
	if minPaths <= 0 {
		minPaths = scancfg.DefaultDriftMinPaths
	}
	ratio := cfg.DriftRatio
	if ratio <= 0 {
		ratio = scancfg.DefaultDriftRatio
	}
	return delta >= minPaths && (baseline <= 0 || float64(delta)/float64(baseline) >= ratio)
}

const wholeTreeOwedPath = "."

func hasWholeTreePath(paths []string) bool {
	return slices.Contains(paths, wholeTreeOwedPath)
}

func unionOwedPaths(existing, added []string) []string {
	if hasWholeTreePath(existing) || hasWholeTreePath(added) {
		return []string{wholeTreeOwedPath}
	}
	return unionSorted(existing, added)
}

func unionSorted(existing, added []string) []string {
	seen := make(map[string]struct{}, len(existing)+len(added))
	out := make([]string, 0, len(existing)+len(added))
	for _, path := range append(append([]string(nil), existing...), added...) {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		out = append(out, path)
	}
	sort.Strings(out)
	return out
}

func subtractSorted(existing, removed []string) []string {
	drop := make(map[string]struct{}, len(removed))
	for _, path := range removed {
		drop[strings.TrimSpace(path)] = struct{}{}
	}
	out := make([]string, 0, len(existing))
	for _, path := range existing {
		if _, found := drop[path]; !found {
			out = append(out, path)
		}
	}
	sort.Strings(out)
	return out
}

func burstIsWholeTree(paths []string, fileCount int, cfg scancfg.CadenceConfig) bool {
	return drifted(len(paths), fileCount, cfg)
}

func absInt(value int) int {
	if value < 0 {
		return -value
	}
	return value
}
