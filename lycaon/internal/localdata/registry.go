package localdata

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/debugpaths"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/workerplacement"
	"github.com/lycaon/lycaon/pkg/api"
)

// ExtensionCacheClear serializes deletion with extension mutations.
type ExtensionCacheClear func(ctx context.Context, clearStorage func() error) error

// SourceCatalogClear serializes deletion with catalog readers and writers.
type SourceCatalogClear func(ctx context.Context, clearStorage func() error) error

// Registry resolves catalog buckets under a config root.
type Registry struct {
	baseDir                 string
	clearWebIndex           func(context.Context) error
	clearSourceObservations func(context.Context) error
	clearSourceCatalog      SourceCatalogClear
	sourceCatalogSpilled    func() int64
	clearExtensions         ExtensionCacheClear
	workerBranchesStatus    WorkerBranchesStatus
	reclaimWorkerBranches   func(context.Context) error
	reclaimSession          SessionReclaim
}

// WorkerBranches is the bucket's inventory across every placement.
type WorkerBranches struct {
	Present bool
	Bytes   int64
	// Unavailable counts recorded branches on an absent volume or whose folder
	// cannot be measured right now.
	Unavailable int64
}

// WorkerBranchesStatus reports the branch trees on disk and their allocated size.
type WorkerBranchesStatus func(context.Context) (WorkerBranches, error)

// SetWorkerBranches configures disk accounting and sealed-tree reclamation.
func (r *Registry) SetWorkerBranches(status WorkerBranchesStatus, reclaim func(context.Context) error) {
	if r == nil {
		return
	}
	r.workerBranchesStatus = status
	r.reclaimWorkerBranches = reclaim
}

// SessionReclaim clears one area of every session that is not in use.
type SessionReclaim func(context.Context, scratch.Area) error

// SetSessionReclaim configures clearing that keeps the storage of sessions still
// in use.
func (r *Registry) SetSessionReclaim(reclaim SessionReclaim) {
	if r != nil {
		r.reclaimSession = reclaim
	}
}

// SetSourceObservationsClear configures observation-cache clearing.
func (r *Registry) SetSourceObservationsClear(fn func(context.Context) error) {
	if r != nil {
		r.clearSourceObservations = fn
	}
}

// SetSourceCatalogClear serializes disk cleanup with the catalog lifecycle.
func (r *Registry) SetSourceCatalogClear(fn SourceCatalogClear) {
	if r != nil {
		r.clearSourceCatalog = fn
	}
}

// SetSourceCatalogSpilled reports bytes held in spill files. They have no
// directory entry, so a size walk alone under-reports the bucket.
func (r *Registry) SetSourceCatalogSpilled(fn func() int64) {
	if r != nil {
		r.sourceCatalogSpilled = fn
	}
}

// SetExtensionCacheClear serializes clearing with extension writes.
func (r *Registry) SetExtensionCacheClear(fn ExtensionCacheClear) {
	if r == nil {
		return
	}
	r.clearExtensions = fn
}

// New builds a registry rooted at baseDir (empty → configdir.UserConfigDir).
func New(baseDir string) (*Registry, error) {
	base := strings.TrimSpace(baseDir)
	if base == "" {
		var err error
		base, err = configdir.UserConfigDir()
		if err != nil {
			return nil, err
		}
	}
	base = filepath.Clean(base)
	return &Registry{baseDir: base}, nil
}

// SetWebIndexClear configures web-index clearing.
func (r *Registry) SetWebIndexClear(fn func(context.Context) error) {
	if r == nil {
		return
	}
	r.clearWebIndex = fn
}

// Status reports a bucket's presence and disk usage.
type Status struct {
	ID      string
	Present bool
	// Rebuildable reports whether the host makes the content again.
	Rebuildable bool
	Bytes       int64
	// Unavailable counts entries the bucket records on an absent volume or whose
	// folder cannot be measured. They are not in Bytes, and clearing leaves them
	// alone.
	Unavailable int64
}

// ClearResult is the per-bucket outcome for a clear request.
type ClearResult struct {
	ID    string
	OK    bool
	Error string
}

// StatusAll returns status in catalog order.
func (r *Registry) StatusAll(ctx context.Context) ([]Status, error) {
	out := make([]Status, 0, len(catalogOrder))
	for _, id := range catalogOrder {
		st, err := r.Status(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, nil
}

// Status reports presence and size for one known bucket id.
func (r *Registry) Status(ctx context.Context, id string) (Status, error) {
	if r == nil {
		return Status{}, fmt.Errorf("localdata registry nil")
	}
	st := Status{ID: id, Rebuildable: api.LocalDataBucketId(id).IsRebuildable()}
	var err error
	switch id {
	case BucketWebIndex:
		p := webIndexPath(r.baseDir)
		st.Present = pathExists(p)
		st.Bytes, err = dirOrFileBytes(p)
	case BucketSourceObservations:
		for _, path := range sourceObservationPaths(r.baseDir) {
			st.Present = st.Present || pathExists(path)
		}
		st.Bytes, err = sourceObservationsBytes(r.baseDir)
	case BucketSourceCatalog:
		p := enginepaths.SourceCatalogCacheRootUnder(r.baseDir)
		st.Bytes, err = dirOrFileBytes(p)
		if r.sourceCatalogSpilled != nil {
			st.Bytes += r.sourceCatalogSpilled()
		}
		st.Present = st.Bytes > 0
	case BucketFetchCache:
		p := enginepaths.FetchCacheRootUnder(r.baseDir)
		st.Present = dirNonEmpty(p)
		st.Bytes, err = dirOrFileBytes(p)
	case BucketOSVCache:
		p := project.OSVCacheDir(r.baseDir)
		st.Present = dirNonEmpty(p)
		st.Bytes, err = dirOrFileBytes(p)
	case BucketModelfeed:
		p := enginepaths.ModelfeedRootUnder(r.baseDir)
		st.Present = dirNonEmpty(p) || pathExists(filepath.Join(p, "api.json"))
		st.Bytes, err = dirOrFileBytes(p)
	case BucketPricingCache:
		p := enginepaths.PricingCacheRootUnder(r.baseDir)
		st.Present = dirNonEmpty(p)
		st.Bytes, err = dirOrFileBytes(p)
	case BucketBrowserCache:
		p := enginepaths.BrowserCacheRootUnder(r.baseDir)
		st.Present = dirNonEmpty(p)
		st.Bytes, err = dirOrFileBytes(p)
	case BucketExtensionCache:
		st.Present = dirNonEmpty(enginepaths.ExtensionsCacheRootUnder(r.baseDir)) || dirNonEmpty(enginepaths.ExtensionsMetaRootUnder(r.baseDir))
		st.Bytes, err = extensionCacheBytes(r.baseDir)
	case BucketDebugLogs:
		st.Present = r.debugLogsPresent()
		st.Bytes, err = debugLogsBytes(r.baseDir)
	case BucketScanScratch:
		st.Present = pathExists(enginepaths.VerifyDetectPathUnder(r.baseDir))
		st.Bytes, err = scanScratchBytes(r.baseDir)
	case BucketWorkerBranches:
		if r.workerBranchesStatus != nil {
			var branches WorkerBranches
			branches, err = r.workerBranchesStatus(ctx)
			st.Present, st.Bytes, st.Unavailable = branches.Present, branches.Bytes, branches.Unavailable
			break
		}
		st, err = r.workerBranchesWithoutEngine(ctx)
	case BucketSessionScratch:
		st.Present, st.Bytes, err = scratch.New(r.baseDir).Inventory(ctx, scratch.WorkFiles)
	case BucketInvestigations:
		st.Present, st.Bytes, err = scratch.New(r.baseDir).Inventory(ctx, scratch.Investigations)
	default:
		return Status{}, fmt.Errorf("unknown local-data bucket %q", id)
	}
	return st, err
}

// purgeWorkerPlacements removes branches on other volumes. A registry this build
// cannot read stays unchanged and must not stand in the way of clearing or
// resetting everything else, which is often how a person recovers.
func purgeWorkerPlacements(ctx context.Context, base string) error {
	_, err := workerplacement.Purge(ctx, base)
	if errors.Is(err, workerplacement.ErrUnknownRegistryFormat) {
		slog.WarnContext(ctx, "left an unreadable worker placement registry in place", "err", err)
		return nil
	}
	return err
}

func (r *Registry) workerBranchesWithoutEngine(ctx context.Context) (Status, error) {
	st := Status{ID: BucketWorkerBranches}
	p := enginepaths.WorkerBranchesRootUnder(r.baseDir)
	st.Present = dirNonEmpty(p)
	bytes, err := dirOrFileBytes(p)
	if err != nil {
		return st, err
	}
	st.Bytes = bytes
	volumes, err := workerplacement.OpenVolumes(r.baseDir)
	if errors.Is(err, workerplacement.ErrUnknownRegistryFormat) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	defer volumes.Close()
	for _, branch := range volumes.PlacedBranches() {
		if !branch.Available {
			st.Unavailable++
			continue
		}
		bytes, err := volumes.TreeBytes(ctx, branch)
		if err != nil {
			return st, err
		}
		st.Present = st.Present || bytes > 0
		st.Bytes += bytes
	}
	return st, nil
}

func (r *Registry) debugLogsPresent() bool {
	return dirNonEmpty(debugpaths.DebugRootUnder(r.baseDir)) ||
		pathExists(debugpaths.DebugRootUnder(r.baseDir))
}

// ClearOne clears a single known bucket. Unknown ids error without side effects.
func (r *Registry) ClearOne(ctx context.Context, id string) error {
	if r == nil {
		return fmt.Errorf("localdata registry nil")
	}
	switch id {
	case BucketWebIndex:
		if r.clearWebIndex == nil {
			// A closed index has no live writer to coordinate with.
			return clearTree(r.baseDir, webIndexPath(r.baseDir))
		}
		return r.clearWebIndex(ctx)
	case BucketSourceObservations:
		if r.clearSourceObservations == nil {
			return clearSourceObservations(r.baseDir)
		}
		if err := r.clearSourceObservations(ctx); err != nil {
			return err
		}
		return clearTree(r.baseDir, enginepaths.RepoOrientationRootUnder(r.baseDir))
	case BucketSourceCatalog:
		clear := func() error {
			return clearDirContents(r.baseDir, enginepaths.SourceCatalogCacheRootUnder(r.baseDir))
		}
		if r.clearSourceCatalog != nil {
			return r.clearSourceCatalog(ctx, clear)
		}
		return clear()
	case BucketFetchCache:
		return clearDirContents(r.baseDir, enginepaths.FetchCacheRootUnder(r.baseDir))
	case BucketOSVCache:
		return clearDirContents(r.baseDir, project.OSVCacheDir(r.baseDir))
	case BucketModelfeed:
		return clearDirContents(r.baseDir, enginepaths.ModelfeedRootUnder(r.baseDir))
	case BucketPricingCache:
		return clearDirContents(r.baseDir, enginepaths.PricingCacheRootUnder(r.baseDir))
	case BucketBrowserCache:
		return clearDirContents(r.baseDir, enginepaths.BrowserCacheRootUnder(r.baseDir))
	case BucketExtensionCache:
		if r.clearExtensions != nil {
			return r.clearExtensions(ctx, func() error { return clearExtensionCache(r.baseDir) })
		}
		return clearExtensionCache(r.baseDir)
	case BucketDebugLogs:
		return clearDebugLogs(r.baseDir)
	case BucketScanScratch:
		return clearScanScratch(r.baseDir)
	case BucketWorkerBranches:
		if r.reclaimWorkerBranches != nil {
			return r.reclaimWorkerBranches(ctx)
		}
		// Without an engine to judge the trees, only an idle root is safe to clear.
		if err := purgeWorkerPlacements(ctx, r.baseDir); err != nil {
			return err
		}
		return clearDirContents(r.baseDir, enginepaths.WorkerBranchesRootUnder(r.baseDir))
	case BucketSessionScratch:
		if r.reclaimSession != nil {
			return r.reclaimSession(ctx, scratch.WorkFiles)
		}
		// Without an engine no session is in use, so every folder is clearable.
		return clearDirContents(r.baseDir, enginepaths.ScratchRootUnder(r.baseDir))
	case BucketInvestigations:
		if r.reclaimSession != nil {
			return r.reclaimSession(ctx, scratch.Investigations)
		}
		return clearDirContents(r.baseDir, filepath.Join(r.baseDir, enginepaths.SessionDatabaseDirName))
	default:
		return fmt.Errorf("unknown local-data bucket %q", id)
	}
}

// ClearBuckets clears known buckets in request order.
func (r *Registry) ClearBuckets(ctx context.Context, ids []string) ([]ClearResult, error) {
	if len(ids) == 0 {
		return nil, fmt.Errorf("buckets required")
	}
	for _, id := range ids {
		if !Known(id) {
			return nil, fmt.Errorf("unknown local-data bucket %q", id)
		}
	}
	results := make([]ClearResult, 0, len(ids))
	for _, id := range ids {
		err := r.ClearOne(ctx, id)
		res := ClearResult{ID: id, OK: err == nil}
		if err != nil {
			res.Error = err.Error()
		}
		results = append(results, res)
	}
	return results, nil
}
