package adapter

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
)

var sharedEagerViews sync.Map // map[string]*eagerViewState

type eagerViewState struct {
	view            *PreparedView
	capture         *statCapture
	syncMu          sync.Mutex
	releaseMu       sync.Mutex
	releasing       atomic.Bool
	settled         bool
	denySourcePaths []string
	gitStore        *privategit.RetainedObjectStore
	gitLeases       []string
	accessCount     atomic.Int64
}

// EagerCopyAdapter materializes a working tree and a pristine tree as its exact base.
type EagerCopyAdapter struct {
	facts     AdapterFacts
	gitStores *gitStoreRegistry
}

// NewEagerCopyAdapter constructs a materialized EagerCopyAdapter.
func NewEagerCopyAdapter() *EagerCopyAdapter {
	return &EagerCopyAdapter{
		facts: AdapterFacts{
			AdapterID:                 AdapterEagerCopy,
			PreparationKind:           PreparationMaterialized,
			UntouchedSourceVisibility: VisibilityFixed,
			CacheRevalidation: CacheRevalidation{
				Mode:                 "fixed_private_seed",
				ExplicitInvalidation: false,
				InvalidationVerified: false,
				AttributeTTL:         0,
			},
			AttributionCompleteness: "materialized_snapshot",
			MetadataCapabilities: MetadataCapabilities{
				SupportsSymlinks:   true,
				SupportsHardLinks:  true,
				SupportsXattrs:     true,
				SupportsChmod:      true,
				SupportsTimestamps: true,
				SupportsPOSIXLocks: true,
				SupportsFlock:      true,
				SupportsFIFOOpen:   true,
			},
			SupportsPrivateGit:        true,
			SupportsCheckpointBarrier: true,
			BarrierHoldBound:          layeredfs.DefaultBarrierHoldBound,
			OtherUserAccess:           OtherUserAccessFileModes,
		},
		gitStores: newGitStoreRegistry(),
	}
}

func (a *EagerCopyAdapter) ID() AdapterID       { return AdapterEagerCopy }
func (a *EagerCopyAdapter) Facts() AdapterFacts { return a.facts }

// Probe verifies private seed creation, read, write, backing confinement, and cleanup.
func (a *EagerCopyAdapter) Probe(ctx context.Context, probeCfg ProbeConfig) (ProbeResult, error) {
	res := ProbeResult{AdapterID: AdapterEagerCopy, Attempts: 1}
	if err := ctx.Err(); err != nil {
		res.ReasonCode = ReasonContextCanceled
		res.Diagnostic = err.Error()
		return res, &AdapterError{AdapterID: AdapterEagerCopy, Op: "probe", ReasonCode: res.ReasonCode, Diagnostic: res.Diagnostic, Cause: err}
	}
	if strings.TrimSpace(probeCfg.RuntimeDir) != "" {
		if err := os.MkdirAll(probeCfg.RuntimeDir, 0o700); err != nil {
			res.ReasonCode = ReasonMountDenied
			res.Diagnostic = err.Error()
			return res, &AdapterError{AdapterID: AdapterEagerCopy, Op: "probe", ReasonCode: res.ReasonCode, Diagnostic: res.Diagnostic, Cause: err}
		}
	}
	probeRoot, err := os.MkdirTemp(probeCfg.RuntimeDir, "lycaon-eager-probe-*")
	if err != nil {
		res.ReasonCode = ReasonMountDenied
		res.Diagnostic = err.Error()
		return res, &AdapterError{AdapterID: AdapterEagerCopy, Op: "probe", ReasonCode: res.ReasonCode, Diagnostic: res.Diagnostic, Cause: err}
	}
	srcDir := filepath.Join(probeRoot, "src")
	backingDir := filepath.Join(probeRoot, "backing")
	for _, d := range []string{srcDir, backingDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			_ = os.RemoveAll(probeRoot)
			res.ReasonCode = ReasonMountDenied
			res.Diagnostic = err.Error()
			return res, &AdapterError{AdapterID: AdapterEagerCopy, Op: "probe", ReasonCode: res.ReasonCode, Diagnostic: res.Diagnostic, Cause: err}
		}
	}
	res.MountExercised = true
	if err := exerciseProbeReadWrite(srcDir, backingDir, &res); err != nil {
		_ = os.RemoveAll(probeRoot)
		return res, &AdapterError{AdapterID: AdapterEagerCopy, Op: "probe", ReasonCode: res.ReasonCode, Diagnostic: res.Diagnostic, Cause: err}
	}
	res.BackingDenialVerified = true
	if err := os.RemoveAll(probeRoot); err != nil {
		res.ReasonCode = ReasonCleanupFailed
		res.Diagnostic = err.Error()
		return res, &AdapterError{AdapterID: AdapterEagerCopy, Op: "probe", ReasonCode: res.ReasonCode, Diagnostic: res.Diagnostic, Cause: err}
	}
	res.CleanedUp = true
	res.Supported = true
	return res, nil
}

// Prepare builds both trees for the selected roots and writes the stat manifest. Nothing is hashed.
// Every failure, including a budget overrun, removes only what this preparation made.
func (a *EagerCopyAdapter) Prepare(ctx context.Context, req PrepareRequest) (*PreparedView, error) {
	narrowed, err := ValidateWorkspaceSelection(req.Grants, req.Selection)
	if err != nil {
		return nil, err
	}
	if err := req.checkWorkerFolder(); err != nil {
		return nil, err
	}
	runtimeViewDir, backingDir, err := initViewDirs(req.ViewID, req.RuntimeDir, req.BackingDir)
	if err != nil {
		return nil, &AdapterError{AdapterID: AdapterEagerCopy, Op: "prepare", ReasonCode: ReasonMountDenied, Diagnostic: err.Error(), Cause: err}
	}
	pristineDir := strings.TrimSpace(req.PristineDir)
	if pristineDir == "" {
		pristineDir = filepath.Join(backingDir, "pristine")
	}
	manifestPath := strings.TrimSpace(req.StatManifestPath)
	if manifestPath == "" {
		manifestPath = filepath.Join(backingDir, "stat-manifest")
	}

	outcome, err := seedSelectedRoots(ctx, req, runtimeViewDir, backingDir, pristineDir, narrowed, a.gitStores)
	if err != nil {
		cleanupFailedPrepare(req, runtimeViewDir, pristineDir, manifestPath, outcome, nil)
		return nil, err
	}

	gitInterceptor := req.GitInterceptor
	if gitInterceptor == nil && len(outcome.gitInterceptMap) > 0 {
		gitInterceptor = &seededGitInterceptor{redirects: outcome.gitInterceptMap}
	}
	core, err := layeredfs.New(layeredfs.Config{
		ViewID:          req.ViewID,
		BackingDir:      backingDir,
		Roots:           outcome.rootSpecs,
		ActiveRootID:    outcome.primaryID,
		ParentLayers:    req.ParentLayers,
		GitInterceptor:  gitInterceptor,
		ObservationSink: req.ObservationSink,
	})
	if err != nil {
		cleanupFailedPrepare(req, runtimeViewDir, pristineDir, manifestPath, outcome, nil)
		return nil, &AdapterError{AdapterID: AdapterEagerCopy, Op: "prepare", ReasonCode: ReasonMountDenied, Diagnostic: err.Error(), Cause: err}
	}
	for _, r := range outcome.preparedRoots {
		if err := core.RegisterLowerProvider(r.RootID, newPristineLowerProvider(r.RootID, r.PristinePath, outcome.records)); err != nil {
			cleanupFailedPrepare(req, runtimeViewDir, pristineDir, manifestPath, outcome, core)
			return nil, err
		}
	}

	takenNS := time.Now().UnixNano()
	header := statManifestHeader{Format: StatManifestFormat, ViewID: req.ViewID, TakenNS: takenNS, Roots: manifestRootsOf(outcome.preparedRoots)}
	if err := writeStatManifest(manifestPath, header, outcome.records); err != nil {
		cleanupFailedPrepare(req, runtimeViewDir, pristineDir, manifestPath, outcome, core)
		return nil, err
	}
	if err := overlayParentLayersOnRoots(outcome.preparedRoots, req.ParentLayers); err != nil {
		cleanupFailedPrepare(req, runtimeViewDir, pristineDir, manifestPath, outcome, core)
		return nil, err
	}
	capture, err := newStatCapture(takenNS, outcome.records, outcome.preparedRoots, req.ParentLayers, backingDir)
	if err != nil {
		cleanupFailedPrepare(req, runtimeViewDir, pristineDir, manifestPath, outcome, core)
		return nil, err
	}

	capture.lentModes = lentModesPath(manifestPath)

	view := &PreparedView{
		ViewID:          req.ViewID,
		AdapterID:       AdapterEagerCopy,
		Facts:           a.facts,
		Roots:           outcome.preparedRoots,
		PrimaryRootID:   outcome.primaryID,
		PrimaryWorkPath: outcome.primaryPath,
		BackingDir:      backingDir,
		RuntimeViewDir:  runtimeViewDir,
		TaskPathHints:   append([]string(nil), req.TaskPathHints...),
		SeededGitRepos:  outcome.seededRepos,
		ObservedEntries: outcome.stats.Entries,
		ObservedBytes:   outcome.logicalBytes,
		Selection:       req.SelectionFacts,
		Materialize:     outcome.stats,
		Core:            core,
	}
	// A materialized view's workers never reach its core, so its backing stays closed until used.
	core.ParkBacking()
	sharedEagerViews.Store(view.ViewID, &eagerViewState{
		view:            view,
		capture:         capture,
		denySourcePaths: outcome.denyPaths,
		gitStore:        outcome.gitStore,
		gitLeases:       outcome.gitLeases,
	})
	return view, nil
}

func manifestRootsOf(roots []PreparedRoot) []manifestRoot {
	out := make([]manifestRoot, 0, len(roots))
	for _, r := range roots {
		out = append(out, manifestRoot(r))
	}
	return out
}

// ReopenRequest names a materialized view an earlier engine process prepared.
type ReopenRequest struct {
	ViewID           string
	RuntimeDir       string
	BackingDir       string
	StatManifestPath string
	// WorkspaceDirs and PristineDir say where the trees are now, which a restored archive moves.
	// Unset, a view is where its manifest recorded it.
	WorkspaceDirs   map[string]string
	PristineDir     string
	ParentLayers    []layeredfs.ParentLayer
	ObservationSink layeredfs.ObservationSink
}

// Reopen rebuilds a materialized view's Core from its stat manifest and pristine tree. The next
// capture re-derives the worker's changes the same way any capture does, so nothing else is needed.
func (a *EagerCopyAdapter) Reopen(ctx context.Context, req ReopenRequest) (*PreparedView, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	header, records, err := loadStatManifest(req.StatManifestPath)
	if err != nil {
		return nil, err
	}
	state, err := a.reopenCopy(req, header, records)
	if err != nil {
		return nil, err
	}
	sharedEagerViews.Store(state.view.ViewID, state)
	return state.view, nil
}

func (a *EagerCopyAdapter) reopenCopy(req ReopenRequest, header statManifestHeader, records []statRecord) (*eagerViewState, error) {
	runtimeViewDir, backingDir, err := initViewDirs(req.ViewID, req.RuntimeDir, req.BackingDir)
	if err != nil {
		return nil, err
	}
	roots := make([]PreparedRoot, 0, len(header.Roots))
	specs := make([]layeredfs.RootSpec, 0, len(header.Roots)+1)
	primaryID, primaryPath := "", ""
	var deny []string
	for _, r := range header.Roots {
		if dir := strings.TrimSpace(req.WorkspaceDirs[r.RootID]); dir != "" {
			r.WorkspacePath = dir
		}
		if req.PristineDir != "" {
			r.PristinePath = filepath.Join(req.PristineDir, r.RootID)
		}
		roots = append(roots, PreparedRoot(r))
		specs = append(specs, layeredfs.RootSpec{ID: r.RootID, Label: r.Label, TrunkPath: r.WorkspacePath, Subroot: r.Subroot, IsPrimary: r.IsPrimary})
		deny = append(deny, r.SourcePath)
		if r.IsPrimary {
			primaryID, primaryPath = r.RootID, r.WorkspacePath
		}
	}
	core, err := layeredfs.New(layeredfs.Config{
		ViewID: req.ViewID, BackingDir: backingDir, Roots: specs, ActiveRootID: primaryID,
		ParentLayers: req.ParentLayers, ObservationSink: req.ObservationSink,
	})
	if err != nil {
		return nil, err
	}
	for _, r := range roots {
		if err := core.RegisterLowerProvider(r.RootID, newPristineLowerProvider(r.RootID, r.PristinePath, records)); err != nil {
			_ = core.ReleaseView()
			return nil, err
		}
	}
	capture, err := newStatCapture(header.TakenNS, records, roots, req.ParentLayers, backingDir)
	if err != nil {
		_ = core.ReleaseView()
		return nil, err
	}
	capture.lentModes = lentModesPath(req.StatManifestPath)
	view := &PreparedView{
		ViewID: req.ViewID, AdapterID: AdapterEagerCopy, Facts: a.facts, Roots: roots, PrimaryRootID: primaryID,
		PrimaryWorkPath: primaryPath, BackingDir: backingDir, RuntimeViewDir: runtimeViewDir, Core: core,
	}
	core.ParkBacking()
	return &eagerViewState{view: view, capture: capture, denySourcePaths: deny}, nil
}

// Forget drops a view that was opened only to read the tree. Unlike Release it leaves the tree alone.
func (a *EagerCopyAdapter) Forget(viewID string) {
	if st, ok := lookupEagerViewState(viewID); ok {
		_ = st.view.Core.ReleaseView()
		sharedEagerViews.CompareAndDelete(viewID, st)
	}
}

// CapturedRepositories names each .git that the view's latest walk met.
func CapturedRepositories(viewID string) []layeredfs.QualifiedPath {
	st, ok := lookupEagerViewState(viewID)
	if !ok {
		return nil
	}
	st.syncMu.Lock()
	defer st.syncMu.Unlock()
	return slices.Clone(st.capture.stats.Repositories)
}

// ChangedPaths lists what differs from the exact base now, reading only files whose stat differs.
func (a *EagerCopyAdapter) ChangedPaths(ctx context.Context, viewID string) ([]layeredfs.QualifiedPath, CaptureStats, error) {
	entries, stats, err := a.ChangedEntries(ctx, viewID)
	if err != nil {
		return nil, stats, err
	}
	paths := make([]layeredfs.QualifiedPath, len(entries))
	for i, entry := range entries {
		paths[i] = entry.Path
	}
	return paths, stats, nil
}

func (a *EagerCopyAdapter) ChangedEntries(ctx context.Context, viewID string) ([]layeredfs.PathChange, CaptureStats, error) {
	st, ok := lookupEagerViewState(viewID)
	if !ok {
		return nil, CaptureStats{}, &AdapterError{AdapterID: AdapterEagerCopy, Op: "changed_paths", ReasonCode: ReasonViewNotFound, Diagnostic: viewID}
	}
	st.syncMu.Lock()
	defer st.syncMu.Unlock()
	if err := st.checkAdmission("changed_paths"); err != nil {
		return nil, CaptureStats{}, err
	}
	entries, err := st.capture.changedEntries(ctx, st.view.Roots)
	st.view.Core.ParkBacking()
	return entries, st.capture.stats, err
}

// IsDirectoryBase reports that the view's manifest names path as a directory.
func (a *EagerCopyAdapter) IsDirectoryBase(viewID string, path layeredfs.QualifiedPath) bool {
	st, ok := lookupEagerViewState(viewID)
	if !ok {
		return false
	}
	st.syncMu.Lock()
	defer st.syncMu.Unlock()
	rec, ok := st.capture.manifest[path]
	return ok && rec.Kind == layeredfs.EntryDirectory
}

// StartCaptureFromView makes the next capture of a copied view compare with what its Core holds
// now. Whoever writes the same changes into Core and tree outside a capture calls it afterwards.
func StartCaptureFromView(viewID string) error {
	st, ok := lookupEagerViewState(viewID)
	if !ok {
		return &AdapterError{AdapterID: AdapterEagerCopy, Op: "start_capture", ReasonCode: ReasonViewNotFound, Diagnostic: viewID}
	}
	st.syncMu.Lock()
	defer st.syncMu.Unlock()
	if err := st.checkAdmission("start_capture"); err != nil {
		return err
	}
	changes, err := st.view.Core.EnumerateChanges(true)
	if err != nil {
		return err
	}
	return st.capture.startFrom(changes)
}

func lookupEagerViewState(viewID string) (*eagerViewState, bool) {
	if v, ok := sharedEagerViews.Load(viewID); ok {
		return v.(*eagerViewState), true
	}
	return nil, false
}

// CommandAccess returns the seeded private paths and confinement facts without re-copying.
func (a *EagerCopyAdapter) CommandAccess(viewID string) (CommandAccessSpec, error) {
	st, ok := lookupEagerViewState(viewID)
	if !ok {
		return CommandAccessSpec{}, &AdapterError{AdapterID: AdapterEagerCopy, Op: "command_access", ReasonCode: ReasonViewNotFound, Diagnostic: viewID}
	}
	if err := st.checkAdmission("command_access"); err != nil {
		return CommandAccessSpec{}, err
	}
	count := st.accessCount.Add(1)
	rootPaths := make(map[string]string, len(st.view.Roots))
	for _, r := range st.view.Roots {
		rootPaths[r.RootID] = r.WorkspacePath
	}
	return CommandAccessSpec{
		ViewID:           viewID,
		AdapterID:        AdapterEagerCopy,
		PrimaryRootID:    st.view.PrimaryRootID,
		WorkDir:          st.view.PrimaryWorkPath,
		RootPaths:        rootPaths,
		HiddenBackingDir: st.view.BackingDir,
		DenyDirectSource: append([]string(nil), st.denySourcePaths...),
		Facts:            a.facts,
		AccessCount:      count,
	}, nil
}

// CheckpointBarrier captures the folder by stat and holds the Core. Nothing holds the folder itself, so a
// program that still writes to it can leave its change half in the capture.
func (a *EagerCopyAdapter) CheckpointBarrier(ctx context.Context, viewID string) (layeredfs.BarrierToken, func() error, error) {
	st, ok := lookupEagerViewState(viewID)
	if !ok {
		return layeredfs.BarrierToken{}, nil, &AdapterError{AdapterID: AdapterEagerCopy, Op: "checkpoint_barrier", ReasonCode: ReasonViewNotFound, Diagnostic: viewID}
	}
	if err := st.checkAdmission("checkpoint_barrier"); err != nil {
		return layeredfs.BarrierToken{}, nil, err
	}
	token, release, err := holdCopiedView(ctx, st.view.Core, func(ctx context.Context) error {
		st.syncMu.Lock()
		defer st.syncMu.Unlock()
		if err := st.checkAdmission("checkpoint_barrier"); err != nil {
			return err
		}
		return st.capture.capture(ctx, st.view)
	})
	if err != nil || release == nil {
		return token, release, err
	}
	return token, func() error {
		err := release()
		st.view.Core.ParkBacking()
		return err
	}, nil
}
