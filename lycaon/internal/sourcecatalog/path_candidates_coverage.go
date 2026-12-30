package sourcecatalog

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sandbox"
)

// ErrCoverageInvalidated is returned by NextPage when the pinned generation,
// invalidation epoch, watcher coverage, directory access, or root attachment is
// invalidated mid-iteration. Callers keep already-emitted output intact and
// resume remaining scopes via Frontier() using each scope's ResumeAfter cursor.
var ErrCoverageInvalidated = errors.New("catalog path candidate coverage invalidated mid-iteration")

// FrontierReason classifies why a scope requires original live traversal.
type FrontierReason string

const (
	FrontierIncompleteGeneration FrontierReason = "incomplete_generation"
	FrontierPendingDiscovery     FrontierReason = "pending_discovery"
	FrontierRefusedDir           FrontierReason = "refused_dir"
	FrontierFault                FrontierReason = "fault"
	FrontierUnindexedBoundary    FrontierReason = "unindexed_boundary"
	FrontierSymlinkBoundary      FrontierReason = "symlink_boundary"
	FrontierInvalidated          FrontierReason = "invalidated"
	FrontierWatcherGap           FrontierReason = "watcher_gap"
	FrontierDetached             FrontierReason = "detached"
	FrontierUnrepresentableQuery FrontierReason = "unrepresentable_query"
)

// LiveFrontierScope is a disjoint root-relative subtree that requires original
// live traversal because the catalog cannot prove completeness or freshness.
// When ResumeAfter is non-empty, live traversal must skip paths <= ResumeAfter
// in CompareTraversalOrder so already-emitted output is never duplicated.
type LiveFrontierScope struct {
	Path        string
	Reason      FrontierReason
	Detail      string
	ResumeAfter string
}

// ScopeCoverageProof records the host-side proofs validated for a candidate
// query against a pinned generation and root identity.
type ScopeCoverageProof struct {
	ProjectID         string
	RootID            string
	RootPath          string
	Subtree           string
	Instance          uint64
	Revision          uint64
	Complete          bool
	Refreshing        bool
	Retired           bool
	InvalidationEpoch uint64
	RepoEpoch         repochange.Epoch
	SettledEpoch      repochange.Epoch
	WatcherComplete   bool
	WatcherFaulted    bool
	AncestorsValid    bool
	// ProvenExclusion reports that the query's predicates can exclude rows
	// soundly. It says nothing about completeness: only Clean, with no live
	// frontier, makes the indexed answer the whole answer.
	ProvenExclusion bool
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
	proof, frontier, _, examined, err := r.evaluateScopeCoverage(ctx, normalizeDir(subtree), true, false, false)
	if err != nil {
		return ScopeCoverageProof{}, nil, err
	}
	if examined > 0 {
		r.RowsRead += int(examined)
		if r.store != nil {
			r.store.work.rowsRead.Add(examined)
			r.store.work.queryRowsExamined.Add(examined)
			catalogQueryRowsExamined.Add(r.store.root.ID, examined)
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
	fullDirty    bool
	dirtyPaths   []string
	settledEpoch repochange.Epoch
	invNext      uint64
	invPaths     map[string]uint64
	invParents   map[string]uint64
}

func snapshotStoreCoverageState(s *indexStore) storeCoverageSnapshot {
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
		fullDirty:    s.full,
		settledEpoch: s.epoch,
		invNext:      s.invalidation.next,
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

func (r *IndexReader) evaluateScopeCoverage(
	ctx context.Context,
	subtree string,
	provenExclusion bool,
	followSymlinks bool,
	unrepresentable bool,
) (ScopeCoverageProof, []LiveFrontierScope, map[string]struct{}, int64, error) {
	snap := snapshotStoreCoverageState(r.store)
	curEpoch := repochange.CurrentEpoch(snap.root.Path)

	proof := ScopeCoverageProof{
		ProjectID:         snap.projectID,
		RootID:            snap.root.ID,
		RootPath:          snap.root.Path,
		Subtree:           subtree,
		Instance:          r.Status.Instance,
		Revision:          r.Status.Revision,
		Complete:          r.Status.Complete,
		Refreshing:        r.Status.Refreshing || snap.refreshing,
		Retired:           snap.retired,
		InvalidationEpoch: snap.invNext,
		RepoEpoch:         curEpoch,
		SettledEpoch:      snap.settledEpoch,
		AncestorsValid:    true,
		ProvenExclusion:   provenExclusion,
	}

	var raw []LiveFrontierScope
	invalidDirs := make(map[string]struct{})
	addInvalid := func(dir string, reason FrontierReason, detail string) {
		dir = normalizeDir(dir)
		invalidDirs[dir] = struct{}{}
		raw = append(raw, LiveFrontierScope{Path: dir, Reason: reason, Detail: detail})
	}

	if snap.retired {
		proof.AncestorsValid = false
		addInvalid(subtree, FrontierDetached, "root store retired or detached")
		merged := mergeDisjointFrontiers(raw, subtree)
		proof.FrontierCount = len(merged)
		return proof, merged, invalidDirs, 0, nil
	}

	r.collectRootLevelFrontiers(snap, &proof, subtree, unrepresentable, &raw, addInvalid)
	r.validateAncestorObservations(ctx, snap, &proof, subtree, &raw, addInvalid)

	var examined int64
	staleInv, invExamined, err := r.collectStaleInvalidations(ctx, subtree, snap.invPaths, snap.invParents)
	if err != nil {
		return ScopeCoverageProof{}, nil, nil, examined, err
	}
	examined += invExamined
	for _, s := range staleInv {
		addInvalid(s.Path, s.Reason, s.Detail)
	}

	sqlScopes, sqlExamined, err := r.collectSQLFrontierScopes(ctx, subtree, followSymlinks)
	if err != nil {
		return ScopeCoverageProof{}, nil, nil, examined, err
	}
	examined += sqlExamined
	for _, s := range sqlScopes {
		if s.Reason == FrontierFault || s.Reason == FrontierPendingDiscovery {
			invalidDirs[s.Path] = struct{}{}
		}
		raw = append(raw, s)
	}

	merged := mergeDisjointFrontiers(raw, subtree)
	proof.FrontierCount = len(merged)
	return proof, merged, invalidDirs, examined, nil
}

func (r *IndexReader) collectRootLevelFrontiers(
	snap storeCoverageSnapshot,
	proof *ScopeCoverageProof,
	subtree string,
	unrepresentable bool,
	raw *[]LiveFrontierScope,
	addInvalid func(dir string, reason FrontierReason, detail string),
) {
	if r.Status.State != StateReady || !r.Status.Complete || r.Status.Error != "" {
		addInvalid(subtree, FrontierIncompleteGeneration, r.Status.Error)
	}
	if snap.curInstance != r.Status.Instance || snap.curStatus.Revision != r.Status.Revision {
		addInvalid(subtree, FrontierInvalidated, "pinned generation superseded")
	}
	watchCov := repochange.Coverage(snap.root.watchRoot())
	proof.WatcherComplete = watchCov.Complete && !watchCov.Faulted
	proof.WatcherFaulted = watchCov.Faulted
	if snap.settledEpoch != (repochange.Epoch{}) && snap.settledEpoch != proof.RepoEpoch {
		addInvalid(subtree, FrontierInvalidated, "repository epoch advanced")
	}
	if snap.refreshing {
		if snap.fullDirty || len(snap.dirtyPaths) == 0 {
			addInvalid(subtree, FrontierInvalidated, "catalog refresh pending")
		} else {
			for _, p := range snap.dirtyPaths {
				addInvalid(p, FrontierInvalidated, "path pending refresh")
				addInvalid(normalizeDir(path.Dir(p)), FrontierInvalidated, "parent pending refresh")
			}
		}
	}
	if !proof.WatcherComplete || proof.WatcherFaulted {
		*raw = append(*raw, LiveFrontierScope{Path: subtree, Reason: FrontierWatcherGap, Detail: "watcher coverage incomplete or faulted"})
	}
	if unrepresentable {
		*raw = append(*raw, LiveFrontierScope{Path: subtree, Reason: FrontierUnrepresentableQuery, Detail: "query cannot be safely narrowed by catalog"})
	}
	if snap.root.OnDemand || snap.policy.rootOnDemand() {
		*raw = append(*raw, LiveFrontierScope{Path: subtree, Reason: FrontierUnindexedBoundary, Detail: "on-demand root"})
	}
}

func (r *IndexReader) validateAncestorObservations(
	ctx context.Context,
	snap storeCoverageSnapshot,
	proof *ScopeCoverageProof,
	subtree string,
	raw *[]LiveFrontierScope,
	addInvalid func(dir string, reason FrontierReason, detail string),
) {
	for _, anc := range indexAncestors(subtree) {
		obs, err := r.store.readObservation(ctx, anc)
		mark := r.store.observationMark(anc)
		if err != nil || !obs.Complete || obs.Failure != "" || obs.Invalidation < mark {
			proof.AncestorsValid = false
			addInvalid(anc, FrontierInvalidated, "ancestor observation missing or stale")
		} else if proof.WatcherComplete && !repochange.DirWatched(snap.root.watchRoot(), anc) {
			proof.WatcherComplete = false
			*raw = append(*raw, LiveFrontierScope{Path: anc, Reason: FrontierWatcherGap, Detail: "ancestor directory not watched"})
		}
	}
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

func (r *IndexReader) collectSQLFrontierScopes(ctx context.Context, subtree string, followSymlinks bool) ([]LiveFrontierScope, int64, error) {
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

	if followSymlinks {
		if scopes, n, err := r.scanPathFrontierQuery(ctx, "SELECT path FROM nodes WHERE indexed=1 AND symlink=1 ORDER BY path", subtree, FrontierSymlinkBoundary); err != nil {
			return nil, examined + n, err
		} else {
			examined += n
			out = append(out, scopes...)
		}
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
		if len(merged) > 0 && frontierSubsumes(merged[len(merged)-1], s) {
			continue
		}
		merged = append(merged, s)
	}
	return merged
}

func frontierSubsumes(outer, inner LiveFrontierScope) bool {
	if outer.Path != inner.Path && !isDescendantPath(inner.Path, outer.Path) {
		return false
	}
	if outer.ResumeAfter == "" {
		return true
	}
	if inner.ResumeAfter != "" && CompareTraversalOrder(outer.ResumeAfter, inner.ResumeAfter) <= 0 {
		return true
	}
	return CompareTraversalOrder(inner.Path, outer.ResumeAfter) > 0
}

// inFrontier reports whether rel is covered by any current LiveFrontierScope.
func (it *PathCandidateIterator) inFrontier(rel string) bool {
	rel = normalizeDir(rel)
	for _, f := range it.frontier {
		if f.Path == "." || rel == f.Path || isDescendantPath(rel, f.Path) {
			if f.ResumeAfter == "" || CompareTraversalOrder(rel, f.ResumeAfter) > 0 {
				return true
			}
		}
	}
	return false
}

// parentObservationValid verifies that parent has a complete, unfailed,
// non-stale DirectoryObservation in the store, caching per parent directory.
func (it *PathCandidateIterator) parentObservationValid(ctx context.Context, parent string) bool {
	parent = normalizeDir(parent)
	if _, bad := it.invalidDirs[parent]; bad {
		return false
	}
	if it.inFrontier(parent) {
		return false
	}
	if it.validParents == nil {
		it.validParents = make(map[string]bool)
	}
	if ok, cached := it.validParents[parent]; cached {
		return ok
	}
	obs, err := it.reader.store.readObservation(ctx, parent)
	mark := it.reader.store.observationMark(parent)
	valid := err == nil && obs.Complete && obs.Failure == "" && obs.Invalidation >= mark
	it.validParents[parent] = valid
	return valid
}

// revalidateForDelivery checks pinned generation, invalidation epoch, watcher
// coverage, root detach, and the complete ancestor directory chain (including
// DirectoryObservation stamps, dev/ino identity, and open/access permissions)
// for the subtree, active DFS stack, and every candidate parent in page.
// On mid-iteration invalidation it discards unemitted buffers and transitions
// remaining unemitted scope into Frontier() with ResumeAfter.
func (it *PathCandidateIterator) revalidateForDelivery(ctx context.Context, page []PathCandidate) error {
	if it.reader == nil || it.reader.store == nil {
		return nil
	}
	snap := snapshotStoreCoverageState(it.reader.store)
	curEpoch := repochange.CurrentEpoch(snap.root.Path)
	watchCov := repochange.Coverage(snap.root.watchRoot())

	var reason FrontierReason
	var detail string
	switch {
	case snap.retired:
		it.proof.Retired = true
		reason = FrontierDetached
		detail = "root store retired or detached mid-iteration"
	case snap.curInstance != it.status.Instance || snap.curStatus.Revision != it.status.Revision:
		reason = FrontierInvalidated
		detail = "pinned generation superseded mid-iteration"
	case snap.invNext != it.proof.InvalidationEpoch:
		it.proof.InvalidationEpoch = snap.invNext
		reason = FrontierInvalidated
		detail = "invalidation epoch advanced mid-iteration"
	case snap.refreshing:
		it.proof.Refreshing = true
		reason = FrontierInvalidated
		detail = "catalog refresh started mid-iteration"
	case curEpoch != it.proof.RepoEpoch:
		it.proof.RepoEpoch = curEpoch
		reason = FrontierInvalidated
		detail = "repository epoch advanced mid-iteration"
	case it.proof.WatcherComplete && (!watchCov.Complete || watchCov.Faulted):
		it.proof.WatcherComplete = false
		it.proof.WatcherFaulted = watchCov.Faulted
		reason = FrontierWatcherGap
		detail = "watcher coverage degraded mid-iteration"
	default:
		if dirReason, dirDetail := it.validateAncestorChains(ctx, page); dirReason != "" {
			reason = dirReason
			detail = dirDetail
		}
	}
	if reason == "" {
		return nil
	}

	it.selItems = nil
	it.dfsStack = nil
	it.done = true
	it.invalidated = true
	it.proof.AncestorsValid = false

	scope := LiveFrontierScope{
		Path:        it.compiled.subtree,
		Reason:      reason,
		Detail:      detail,
		ResumeAfter: it.lastEmitted,
	}
	it.frontier = mergeDisjointFrontiers(append(it.frontier, scope), it.compiled.subtree)
	it.proof.FrontierCount = len(it.frontier)
	it.stats.FrontierScopes = int64(len(it.frontier))
	return ErrCoverageInvalidated
}

// validateAncestorChains verifies every relevant ancestor directory (subtree
// ancestors, active DFS stack, and all candidate parent chains in page) against
// its DirectoryObservation stamp, live dev/ino identity, and readability.
func (it *PathCandidateIterator) validateAncestorChains(ctx context.Context, page []PathCandidate) (FrontierReason, string) {
	if it.root.Path == "" {
		return "", ""
	}
	dirs := it.collectDirsToValidate(page)
	if len(dirs) == 0 {
		return "", ""
	}
	osRoot, err := os.OpenRoot(it.root.Path)
	if err != nil {
		return FrontierFault, err.Error()
	}
	defer func() { _ = osRoot.Close() }()

	if it.dirBaselines == nil {
		it.dirBaselines = make(map[string]os.FileInfo)
	}
	for _, dir := range dirs {
		if reason, detail := it.validateOneDirectory(ctx, osRoot, dir); reason != "" {
			return reason, detail
		}
	}
	return "", ""
}

func (it *PathCandidateIterator) collectDirsToValidate(page []PathCandidate) []string {
	seen := make(map[string]struct{}, 4+len(it.dfsStack)+len(page))
	var dirs []string
	addChain := func(dir string) {
		for _, anc := range indexAncestors(normalizeDir(dir)) {
			if _, ok := seen[anc]; ok {
				continue
			}
			seen[anc] = struct{}{}
			dirs = append(dirs, anc)
		}
	}
	addChain(it.compiled.subtree)
	for _, f := range it.dfsStack {
		addChain(f.dir)
	}
	for _, cand := range page {
		if cand.Parent != "" {
			addChain(cand.Parent)
		}
		if cand.Kind == EntryKindDir {
			addChain(cand.Path)
		}
	}
	return dirs
}

func (it *PathCandidateIterator) validateOneDirectory(ctx context.Context, osRoot *os.Root, dir string) (FrontierReason, string) {
	obs, obsErr := it.reader.store.readObservation(ctx, dir)
	mark := it.reader.store.observationMark(dir)
	if obsErr != nil || !obs.Complete || obs.Failure != "" || obs.Invalidation < mark {
		return FrontierInvalidated, "directory observation missing or stale: " + dir
	}
	rel := filepath.FromSlash(dir)
	info, err := osRoot.Lstat(rel)
	if err != nil {
		return FrontierFault, err.Error()
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return FrontierInvalidated, "directory replaced mid-iteration: " + dir
	}
	if obs.Stamp.Known {
		liveStamp := fspath.ObserveFile(info)
		if !liveStamp.Known || liveStamp != obs.Stamp {
			return FrontierInvalidated, "directory stamp changed mid-iteration: " + dir
		}
	}
	if baseline, ok := it.dirBaselines[dir]; ok {
		if !os.SameFile(baseline, info) || baseline.Mode() != info.Mode() {
			return FrontierInvalidated, "directory identity or mode changed mid-iteration: " + dir
		}
	} else {
		it.dirBaselines[dir] = info
	}
	f, err := it.openDirForCheck(osRoot, rel)
	if err != nil {
		return FrontierFault, err.Error()
	}
	_ = f.Close()
	return "", ""
}

func (it *PathCandidateIterator) openDirForCheck(osRoot *os.Root, rel string) (*os.File, error) {
	if it.openDirHook != nil {
		return it.openDirHook(osRoot, rel)
	}
	return osRoot.Open(rel)
}

// maxCountedFrontiers bounds generated SQL frontier-exclusion expressions and
// per-frontier count scans. Above this bound, SubtreeEntryCount reports
// measured=false so callers decline before output and run ordinary traversal.
const maxCountedFrontiers = 32

func (it *PathCandidateIterator) baseCountScopeClauses() (clauses []string, args []any, coveredAll bool) {
	clauses = []string{"indexed=1", "path<>?"}
	args = []any{it.compiled.subtree}
	if it.compiled.subtree != "." {
		clauses = append(clauses, "path>=? AND path<?")
		args = append(args, it.compiled.subtree+"/", it.compiled.subtree+"0")
	}
	if it.compiled.hasMaxDepth {
		clauses = append(clauses, "depth<=?")
		args = append(args, it.compiled.maxDepth)
	}
	for _, f := range it.frontier {
		if f.Path == "." {
			return nil, nil, true
		}
		clauses = append(clauses, "NOT (path=? OR (path>=? AND path<?))")
		args = append(args, f.Path, f.Path+"/", f.Path+"0")
	}
	return clauses, args, false
}

// SubtreeEntryCount returns the total count of indexed descendant entries under
// the queried subtree outside any live frontier scopes (respecting MaxDepth
// when set) and whether the root generation is measured (complete with no
// bounded/refused directories and within maxCountedFrontiers).
func (it *PathCandidateIterator) SubtreeEntryCount(ctx context.Context) (int64, bool, error) {
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	if it == nil || it.reader == nil || it.proof.Retired || !it.proof.AncestorsValid {
		return 0, false, nil
	}
	if len(it.frontier) > maxCountedFrontiers {
		return 0, false, nil
	}
	if it.status.State != StateReady || !it.status.Complete || it.status.Refreshing || it.status.Error != "" {
		return 0, false, nil
	}
	cov, err := it.reader.Coverage(ctx)
	if err != nil {
		return 0, false, err
	}
	if !cov.DiscoveryComplete || cov.Refreshing || cov.Error != "" || cov.BoundedDirectories > 0 {
		return 0, false, nil
	}
	clauses, args, coveredAll := it.baseCountScopeClauses()
	if coveredAll {
		return 0, true, nil
	}
	var count int64
	// #nosec G202 -- clauses are internal fixed templates; all values are bound.
	err = it.reader.tx.QueryRowContext(ctx, "SELECT count(*) FROM nodes WHERE "+strings.Join(clauses, " AND "), args...).Scan(&count)
	it.stats.SubtreeCountQueries++
	it.recordExamined(1)
	if err != nil {
		return 0, false, err
	}
	return count, true, nil
}

// SubtreeEntryCountBetween counts indexed descendant entries under the queried
// subtree (outside it.frontier and respecting MaxDepth) that lie strictly after
// after (when non-empty and not equal to subtree) and strictly before before in
// component-wise unsigned byte traversal order, plus direct children of strict
// ancestors of before under subtree.
func (it *PathCandidateIterator) SubtreeEntryCountBetween(ctx context.Context, after, before string) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if it == nil || it.reader == nil || before == "" {
		return 0, nil
	}
	if len(it.frontier) > maxCountedFrontiers {
		return 0, errors.New("frontier count exceeds bounded count limit")
	}
	clauses, args, coveredAll := it.baseCountScopeClauses()
	if coveredAll {
		return 0, nil
	}
	lessBefore, beforeArgs := traversalOrderAndSiblingsClause(it.compiled.subtree, before)
	clauses = append(clauses, "path<>?", lessBefore)
	args = append(args, before)
	args = append(args, beforeArgs...)
	if after != "" && after != it.compiled.subtree {
		lessAfter, afterArgs := traversalOrderAndSiblingsClause(it.compiled.subtree, after)
		clauses = append(clauses, "path<>?", "NOT "+lessAfter)
		args = append(args, after)
		args = append(args, afterArgs...)
	}
	var count int64
	// #nosec G202 -- clauses are internal fixed templates; all values are bound.
	err := it.reader.tx.QueryRowContext(ctx, "SELECT count(*) FROM nodes WHERE "+strings.Join(clauses, " AND "), args...).Scan(&count)
	it.stats.SubtreeCountQueries++
	it.recordExamined(1)
	if err != nil {
		return 0, err
	}
	return count, nil
}

// traversalOrderAndSiblingsClause returns a SQL WHERE expression matching paths
// that an ordinary pre-order directory walker has already charged before
// entering target: every path strictly before target in component-wise traversal
// order, plus every direct child of each strict ancestor of target under subtree.
func traversalOrderAndSiblingsClause(subtree, target string) (string, []any) {
	lessExpr, args := traversalOrderLessClause(target)
	ancs := strictAncestorsUnder(subtree, target)
	if len(ancs) == 0 {
		return lessExpr, args
	}
	placeholders := make([]string, len(ancs))
	for i, anc := range ancs {
		placeholders[i] = "?"
		args = append(args, anc)
	}
	return "(" + lessExpr + " OR parent IN (" + strings.Join(placeholders, ",") + "))", args
}

func strictAncestorsUnder(subtree, target string) []string {
	target = trimTraversalRoot(target)
	if target == "" {
		return nil
	}
	sub := trimTraversalRoot(subtree)
	parts := strings.Split(target, "/")
	var out []string
	if sub == "" {
		out = append(out, ".")
	}
	cur := ""
	for i := 0; i < len(parts)-1; i++ {
		if i == 0 {
			cur = parts[0]
		} else {
			cur += "/" + parts[i]
		}
		if sub == "" || cur == sub || strings.HasPrefix(cur, sub+"/") {
			out = append(out, cur)
		}
	}
	return out
}

// traversalOrderLessClause returns a SQL WHERE expression and bound arguments
// matching paths strictly less than target in component-wise unsigned byte
// traversal order. All slicing and slash searches operate on CAST(path AS BLOB)
// so byte offsets match Go's len(prefix) across multibyte UTF-8 paths.
func traversalOrderLessClause(target string) (string, []any) {
	target = trimTraversalRoot(target)
	if target == "" {
		return "0=1", nil
	}
	parts := strings.Split(target, "/")
	var arms []string
	var args []any
	prefix := ""
	for i, part := range parts {
		if i == 0 {
			arms = append(arms, "(CASE WHEN instr(CAST(path AS BLOB),X'2F')>0 THEN substr(CAST(path AS BLOB),1,instr(CAST(path AS BLOB),X'2F')-1) ELSE CAST(path AS BLOB) END)<CAST(? AS BLOB)")
			args = append(args, part)
			prefix = part
			continue
		}
		arms = append(arms, "path=?")
		args = append(args, prefix)
		off := len(prefix) + 2
		arms = append(arms, "(path>=? AND path<? AND (CASE WHEN instr(substr(CAST(path AS BLOB),?),X'2F')>0 THEN substr(CAST(path AS BLOB),?,instr(substr(CAST(path AS BLOB),?),X'2F')-1) ELSE substr(CAST(path AS BLOB),?) END)<CAST(? AS BLOB))")
		args = append(args, prefix+"/", prefix+"0", off, off, off, off, part)
		prefix = prefix + "/" + part
	}
	return "(" + strings.Join(arms, " OR ") + ")", args
}
