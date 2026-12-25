package sourcecatalog

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sandbox"
)

// FrontierReason classifies why a scope requires original live traversal.
type FrontierReason string

const (
	FrontierIncompleteGeneration FrontierReason = "incomplete_generation"
	FrontierPendingDiscovery     FrontierReason = "pending_discovery"
	FrontierRefusedDir           FrontierReason = "refused_dir"
	FrontierFault                FrontierReason = "fault"
	FrontierUnindexedBoundary    FrontierReason = "unindexed_boundary"
	FrontierInvalidated          FrontierReason = "invalidated"
	FrontierWatcherGap           FrontierReason = "watcher_gap"
	FrontierDetached             FrontierReason = "detached"
)

// LiveFrontierScope is a disjoint root-relative subtree that requires original
// live traversal because the catalog cannot prove completeness or freshness.
type LiveFrontierScope struct {
	Path   string
	Reason FrontierReason
	Detail string
}

// ScopeCoverageProof records the host-side proofs validated for a scope against
// a pinned generation and root identity.
type ScopeCoverageProof struct {
	ProjectID       string
	RootID          string
	RootPath        string
	Subtree         string
	Instance        uint64
	Revision        uint64
	Complete        bool
	Refreshing      bool
	Retired         bool
	RepoEpoch       repochange.Epoch
	SettledEpoch    repochange.Epoch
	WatcherComplete bool
	WatcherFaulted  bool
	AncestorsValid  bool
	FrontierCount   int
}

// Clean reports whether the catalog proves complete, fresh, authoritative
// coverage for the queried scope with no live frontier required.
func (p ScopeCoverageProof) Clean() bool {
	return !p.Retired &&
		p.Complete &&
		!p.Refreshing &&
		p.WatcherComplete &&
		!p.WatcherFaulted &&
		p.AncestorsValid &&
		p.FrontierCount == 0
}

// ValidateScopeCoverage evaluates the current coverage proof and disjoint live
// frontier for subtree against this reader's pinned generation.
func (r *IndexReader) ValidateScopeCoverage(ctx context.Context, subtree string) (ScopeCoverageProof, []LiveFrontierScope, error) {
	if err := ctx.Err(); err != nil {
		return ScopeCoverageProof{}, nil, err
	}
	if r == nil {
		return ScopeCoverageProof{}, nil, errors.New("nil catalog index reader")
	}
	proof, frontier, examined, err := r.evaluateScopeCoverage(ctx, normalizeDir(subtree))
	if err != nil {
		return ScopeCoverageProof{}, nil, err
	}
	if examined > 0 {
		r.RowsRead += int(examined)
		if r.store != nil {
			r.store.work.rowsRead.Add(examined)
		}
	}
	return proof, frontier, nil
}

type storeCoverageSnapshot struct {
	projectID    string
	root         Root
	policy       walkPolicy
	retired      bool
	curStatus    TreeStatus
	curInstance  uint64
	refreshing   bool
	delivering   bool
	fullDirty    bool
	dirtyPaths   []string
	settledEpoch repochange.Epoch
	invPaths     map[string]uint64
	invParents   map[string]uint64
}

func snapshotStoreCoverageState(s *indexStore) storeCoverageSnapshot {
	// Asked first: a delivery that ends in between has left its marks below.
	delivering := repochange.Delivering(s.root.watchRoot(), s.root.Path)
	s.mu.Lock()
	defer s.mu.Unlock()
	snap := storeCoverageSnapshot{
		projectID:    s.projectID,
		root:         s.root,
		policy:       s.walkPolicy(),
		retired:      s.retired || s.pins.drained,
		curStatus:    s.status,
		curInstance:  s.instance,
		refreshing:   s.refreshingLocked(),
		delivering:   delivering,
		fullDirty:    s.full,
		settledEpoch: s.epoch,
	}
	if len(s.dirty) > 0 {
		snap.dirtyPaths = make([]string, 0, len(s.dirty))
		for p := range s.dirty {
			snap.dirtyPaths = append(snap.dirtyPaths, p)
		}
	}
	if len(s.invalidation.paths) > 0 {
		snap.invPaths = maps.Clone(s.invalidation.paths)
	}
	if len(s.invalidation.parents) > 0 {
		snap.invParents = maps.Clone(s.invalidation.parents)
	}
	return snap
}

func (r *IndexReader) evaluateScopeCoverage(ctx context.Context, subtree string) (ScopeCoverageProof, []LiveFrontierScope, int64, error) {
	snap := snapshotStoreCoverageState(r.store)
	proof := ScopeCoverageProof{
		ProjectID:      snap.projectID,
		RootID:         snap.root.ID,
		RootPath:       snap.root.Path,
		Subtree:        subtree,
		Instance:       r.Status.Instance,
		Revision:       r.Status.Revision,
		Complete:       r.Status.Complete,
		Refreshing:     r.Status.Refreshing || snap.refreshing,
		Retired:        snap.retired,
		RepoEpoch:      repochange.CurrentEpoch(snap.root.Path),
		SettledEpoch:   snap.settledEpoch,
		AncestorsValid: true,
	}

	if snap.retired {
		proof.AncestorsValid = false
		merged := mergeDisjointFrontiers([]LiveFrontierScope{{Path: subtree, Reason: FrontierDetached, Detail: "root store retired or detached"}}, subtree)
		proof.FrontierCount = len(merged)
		return proof, merged, 0, nil
	}

	raw := r.collectRootLevelFrontiers(snap, &proof, subtree)
	raw = append(raw, r.validateAncestorObservations(ctx, snap, &proof, subtree)...)

	var examined int64
	stale, n, err := r.collectStaleInvalidations(ctx, subtree, snap.invPaths, snap.invParents)
	examined += n
	if err != nil {
		return ScopeCoverageProof{}, nil, examined, err
	}
	raw = append(raw, stale...)

	recorded, n, err := r.collectSQLFrontierScopes(ctx, subtree)
	examined += n
	if err != nil {
		return ScopeCoverageProof{}, nil, examined, err
	}
	raw = append(raw, recorded...)

	merged := mergeDisjointFrontiers(raw, subtree)
	proof.FrontierCount = len(merged)
	return proof, merged, examined, nil
}

func (r *IndexReader) collectRootLevelFrontiers(snap storeCoverageSnapshot, proof *ScopeCoverageProof, subtree string) []LiveFrontierScope {
	var out []LiveFrontierScope
	add := func(dir string, reason FrontierReason, detail string) {
		out = append(out, LiveFrontierScope{Path: dir, Reason: reason, Detail: detail})
	}
	if r.Status.State != StateReady || !r.Status.Complete || r.Status.Error != "" {
		add(subtree, FrontierIncompleteGeneration, r.Status.Error)
	}
	if snap.curInstance != r.Status.Instance || snap.curStatus.Revision != r.Status.Revision {
		add(subtree, FrontierInvalidated, "pinned generation superseded")
	}
	watchCov := repochange.Coverage(snap.root.watchRoot())
	proof.WatcherComplete = watchCov.Complete && !watchCov.Faulted
	proof.WatcherFaulted = watchCov.Faulted
	if snap.settledEpoch != (repochange.Epoch{}) && snap.settledEpoch != proof.RepoEpoch {
		add(subtree, FrontierInvalidated, "repository epoch advanced")
	}
	if snap.delivering {
		add(subtree, FrontierInvalidated, "repository change not delivered yet")
	}
	if snap.refreshing {
		if snap.fullDirty || len(snap.dirtyPaths) == 0 {
			add(subtree, FrontierInvalidated, "catalog refresh pending")
		} else {
			for _, p := range snap.dirtyPaths {
				add(p, FrontierInvalidated, "path pending refresh")
				add(path.Dir(p), FrontierInvalidated, "parent pending refresh")
			}
		}
	}
	if !proof.WatcherComplete {
		add(subtree, FrontierWatcherGap, "watcher coverage incomplete or faulted")
	}
	if snap.root.OnDemand || snap.policy.rootOnDemand() {
		add(subtree, FrontierUnindexedBoundary, "on-demand root")
	}
	return out
}

func (r *IndexReader) validateAncestorObservations(ctx context.Context, snap storeCoverageSnapshot, proof *ScopeCoverageProof, subtree string) []LiveFrontierScope {
	var out []LiveFrontierScope
	for _, anc := range indexAncestors(subtree) {
		obs, err := r.store.readObservation(ctx, anc)
		mark := r.store.observationMark(anc)
		if err != nil || !obs.Complete || obs.Failure != "" || obs.Invalidation < mark {
			proof.AncestorsValid = false
			out = append(out, LiveFrontierScope{Path: anc, Reason: FrontierInvalidated, Detail: "ancestor observation missing or stale"})
		} else if proof.WatcherComplete && !repochange.DirWatched(snap.root.watchRoot(), anc) {
			proof.WatcherComplete = false
			out = append(out, LiveFrontierScope{Path: anc, Reason: FrontierWatcherGap, Detail: "ancestor directory not watched"})
		}
	}
	return out
}

func (r *IndexReader) collectStaleInvalidations(
	ctx context.Context,
	subtree string,
	invPaths map[string]uint64,
	invParents map[string]uint64,
) ([]LiveFrontierScope, int64, error) {
	var out []LiveFrontierScope
	var examined int64
	checkDir := func(dir string, mark uint64) error {
		obs, err := r.store.readObservation(ctx, dir)
		if err != nil && !errors.Is(err, pagedview.ErrMissing) && !errors.Is(err, pagedview.ErrExpired) {
			return err
		}
		if err != nil || !obs.Complete || obs.Failure != "" || obs.Invalidation < mark {
			out = append(out, LiveFrontierScope{
				Path:   dir,
				Reason: FrontierInvalidated,
				Detail: "observation stale relative to invalidation epoch",
			})
		}
		return nil
	}
	for dir, mark := range invParents {
		if !pathOverlapsSubtree(dir, subtree) {
			continue
		}
		if dir != "." {
			isDir, err := r.isIndexedDir(ctx, dir)
			examined++
			if err != nil {
				return nil, examined, err
			}
			if !isDir {
				continue
			}
		}
		if err := checkDir(dir, mark); err != nil {
			return nil, examined, err
		}
	}
	for p, mark := range invPaths {
		if !pathOverlapsSubtree(p, subtree) {
			continue
		}
		isDir, err := r.isIndexedDir(ctx, p)
		examined++
		if err != nil {
			return nil, examined, err
		}
		if !isDir {
			continue
		}
		if err := checkDir(p, mark); err != nil {
			return nil, examined, err
		}
	}
	return out, examined, nil
}

func (r *IndexReader) isIndexedDir(ctx context.Context, rel string) (bool, error) {
	var isDir, isSymlink bool
	err := r.tx.QueryRowContext(ctx, "SELECT is_dir,symlink FROM nodes WHERE path=? AND indexed=1", rel).Scan(&isDir, &isSymlink)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return isDir && !isSymlink, nil
}

func (r *IndexReader) collectSQLFrontierScopes(ctx context.Context, subtree string) ([]LiveFrontierScope, int64, error) {
	var out []LiveFrontierScope
	var examined int64

	if scopes, n, err := r.scanPathFrontierQuery(ctx, "SELECT path FROM frontier ORDER BY path", subtree, FrontierPendingDiscovery); err != nil {
		return nil, examined + n, err
	} else {
		examined += n
		out = append(out, scopes...)
	}

	if scopes, n, err := r.scanRefusedDirScopes(ctx, subtree); err != nil {
		return nil, examined + n, err
	} else {
		examined += n
		out = append(out, scopes...)
	}

	if scopes, n, err := r.scanPathFrontierQuery(ctx, "SELECT path FROM faults ORDER BY path", subtree, FrontierFault); err != nil {
		return nil, examined + n, err
	} else {
		examined += n
		out = append(out, scopes...)
	}

	return out, examined, nil
}

func (r *IndexReader) scanPathFrontierQuery(ctx context.Context, query, subtree string, reason FrontierReason) ([]LiveFrontierScope, int64, error) {
	rows, err := r.tx.QueryContext(ctx, query)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()
	var out []LiveFrontierScope
	var examined int64
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, examined, err
		}
		examined++
		p = normalizeDir(p)
		if pathOverlapsSubtree(p, subtree) {
			out = append(out, LiveFrontierScope{Path: p, Reason: reason})
		}
	}
	return out, examined, rows.Err()
}

func (r *IndexReader) scanRefusedDirScopes(ctx context.Context, subtree string) ([]LiveFrontierScope, int64, error) {
	rows, err := r.tx.QueryContext(ctx, "SELECT path, refused FROM nodes INDEXED BY refused_dirs WHERE refused<>''")
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()
	var out []LiveFrontierScope
	var examined int64
	for rows.Next() {
		var p, refused string
		if err := rows.Scan(&p, &refused); err != nil {
			return nil, examined, err
		}
		examined++
		p = normalizeDir(p)
		if !pathOverlapsSubtree(p, subtree) {
			continue
		}
		reason := FrontierRefusedDir
		if refused == string(sandbox.BoundaryLazy) {
			reason = FrontierUnindexedBoundary
		}
		out = append(out, LiveFrontierScope{Path: p, Reason: reason, Detail: refused})
	}
	return out, examined, rows.Err()
}

func pathOverlapsSubtree(p, subtree string) bool {
	p = normalizeDir(p)
	subtree = normalizeDir(subtree)
	if subtree == "." || p == "." || p == subtree {
		return true
	}
	return isDescendantPath(p, subtree) || isDescendantPath(subtree, p)
}

func isDescendantPath(candidate, ancestor string) bool {
	if ancestor == "." {
		return candidate != "."
	}
	return strings.HasPrefix(candidate, ancestor+"/")
}

// mergeDisjointFrontiers clamps scopes to subtree, sorts them in component-wise
// traversal order, and collapses any nested/duplicate scopes so the output is
// strictly disjoint.
func mergeDisjointFrontiers(scopes []LiveFrontierScope, subtree string) []LiveFrontierScope {
	if len(scopes) == 0 {
		return nil
	}
	subtree = normalizeDir(subtree)
	clamped := make([]LiveFrontierScope, 0, len(scopes))
	for _, s := range scopes {
		p := normalizeDir(s.Path)
		if !pathOverlapsSubtree(p, subtree) {
			continue
		}
		if subtree != "." && (p == "." || isDescendantPath(subtree, p)) {
			p = subtree
		}
		s.Path = p
		clamped = append(clamped, s)
	}
	if len(clamped) == 0 {
		return nil
	}
	slices.SortFunc(clamped, func(a, b LiveFrontierScope) int {
		if cmp := CompareTraversalOrder(a.Path, b.Path); cmp != 0 {
			return cmp
		}
		return strings.Compare(string(a.Reason), string(b.Reason))
	})
	merged := clamped[:0]
	for _, s := range clamped {
		if len(merged) > 0 {
			outer := merged[len(merged)-1].Path
			if s.Path == outer || isDescendantPath(s.Path, outer) {
				continue
			}
		}
		merged = append(merged, s)
	}
	return merged
}

// CompareTraversalOrder compares two root-relative paths by component-wise
// unsigned byte order (pre-order directory traversal: parents precede their
// descendants, and sibling components compare by unsigned bytes).
func CompareTraversalOrder(a, b string) int {
	a = trimTraversalRoot(a)
	b = trimTraversalRoot(b)
	for {
		if a == "" {
			if b == "" {
				return 0
			}
			return -1
		}
		if b == "" {
			return 1
		}
		var ca, cb string
		if i := strings.IndexByte(a, '/'); i >= 0 {
			ca, a = a[:i], a[i+1:]
		} else {
			ca, a = a, ""
		}
		if i := strings.IndexByte(b, '/'); i >= 0 {
			cb, b = b[:i], b[i+1:]
		} else {
			cb, b = b, ""
		}
		if cmp := strings.Compare(ca, cb); cmp != 0 {
			return cmp
		}
	}
}

func trimTraversalRoot(p string) string {
	if p == "" || p == "." {
		return ""
	}
	return strings.TrimPrefix(p, "./")
}
