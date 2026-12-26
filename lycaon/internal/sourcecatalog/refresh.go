package sourcecatalog

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sandbox"
)

type claimResult struct {
	snapshot Snapshot
	place    placeStamp
	record   *record
	// build is the build in flight, nil when the record needs none.
	build *rootBuild
	// context is set when this claim must run the build.
	context context.Context
}

// startBuild claims root's record and starts the build it needs, if any.
func (c *Catalog) startBuild(ctx context.Context, projectID string, root Root) (Snapshot, placeStamp, *rootBuild) {
	key := rootKey(projectID, root)
	claim := c.claim(ctx, key, projectID, []Root{root})
	if claim.context != nil {
		go c.runRootBuild(claim.context, root, key, claim.record, claim.build) //nolint:contextcheck // claim derives and registers this cancelable context from ctx.
	}
	return claim.snapshot, claim.place, claim.build
}

// joinBuild waits for build without owning its lifetime.
func (c *Catalog) joinBuild(ctx context.Context, projectID string, root Root, build *rootBuild) (Snapshot, error) {
	key := rootKey(projectID, root)
	leave := build.readers.Add(backgroundwork.PriorityInteractive)
	defer leave()
	select {
	case <-ctx.Done():
		return c.held(key, root), fmt.Errorf("catalog root %s: %w", root.ID, ctx.Err())
	case <-build.done:
	}
	snapshot, err := build.snapshot, build.err
	if err == nil {
		return snapshot, nil
	}
	if snapshot.State != StateFailed || buildStopped(err) {
		err = fmt.Errorf("%w: %w", ErrRefreshUnresolved, err)
	}
	return c.held(key, root), fmt.Errorf("catalog root %s: %w", root.ID, err)
}

// runRootBuild detaches admitted walks from request cancellation.
func (c *Catalog) runRootBuild(ctx context.Context, root Root, key string, rec *record, build *rootBuild) {
	if ctx.Err() != nil {
		c.publish(key, rec, root, Snapshot{Roots: []Root{root}}, placeStamp{}, ctx.Err())
		return
	}
	started := time.Now()
	_, _ = c.Trees.resolveAndNotePhysicalDir(root.Path)
	if watchRoot := root.watchRoot(); watchRoot != root.Path {
		_, _ = c.Trees.resolveAndNotePhysicalDir(watchRoot)
	}
	place := c.Trees.places.rootStamp(root)
	snapshot, buildErr := c.buildRoot(ctx, rec, root, place, &build.readers)
	if buildErr != nil {
		slog.WarnContext(ctx, "source catalog root walk failed",
			"root", root.Path, "duration_ms", time.Since(started).Milliseconds(), "err", buildErr)
	} else {
		slog.InfoContext(ctx, "source catalog root walked",
			"root", root.Path, "duration_ms", time.Since(started).Milliseconds(),
			"entries", len(snapshot.Entries), "moving", snapshot.Moving)
	}
	if hook := c.beforeBuildPublish; hook != nil {
		hook(root.Path)
	}
	c.publish(key, rec, root, snapshot, place, buildErr)
}

// buildStopped reports a canceled build, which says nothing about the tree.
func buildStopped(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, errRootReleased)
}

func (c *Catalog) buildRoot(
	ctx context.Context,
	rec *record,
	root Root,
	place placeStamp,
	readers *backgroundwork.PriorityGroup,
) (Snapshot, error) {
	// The record admits one build at a time and the walk reads its epoch after
	// admission, so queued builds have nothing to supersede.
	ctx, release, err := admitMetadata(ctx, c.Trees.broker, backgroundwork.Request{
		// Each generation has one metadata lane.
		Lane:     root.Path,
		Priority: backgroundwork.PriorityProactive, Interests: readers,
		Resources: []backgroundwork.Resource{backgroundwork.ResourceMetadata},
	}, c.Trees.volumesBelow(root.Path), root.Path)
	if err != nil {
		return Snapshot{Roots: []Root{root}}, err
	}
	defer release()
	epoch := repochange.CurrentEpoch(root.Path)
	snapshot, err := c.reconcile(ctx, rec, root, place)
	if err != nil || snapshot.Moving {
		return snapshot, err
	}
	if !repochange.EpochCurrent(root.Path, epoch) {
		// Changes this catalog classified during the walk are pending in the
		// record; only an unclassified advance leaves the generation unpinned.
		observed := c.observedEpoch(rec)
		if !repochange.EpochCurrent(root.Path, observed) {
			snapshot.Moving = true
			snapshot.Epochs = nil
			return snapshot, nil
		}
		epoch = observed
	}
	snapshot.Epochs = map[string]repochange.Epoch{root.ID: epoch}
	return snapshot, nil
}

func (c *Catalog) observedEpoch(rec *record) repochange.Epoch {
	c.mu.Lock()
	defer c.mu.Unlock()
	if rec == nil || rec.released {
		return repochange.Epoch{}
	}
	return rec.observed
}

func (c *Catalog) recordPhysicalKeys(_ string, root Root) (repochange.PhysicalKey, repochange.PhysicalKey) {
	return c.Trees.places.physicalKey(root.Path), c.Trees.places.watchPhysicalKey(root)
}

func (c *Catalog) claim(ctx context.Context, key, projectID string, roots []Root) claimResult {
	c.mu.Lock()
	now := c.now()
	rec := c.records[key]
	if rec == nil {
		rec = &record{
			projectID: projectID, signature: key, roots: append([]Root(nil), roots...),
			scoped: scopedRoots(roots), stale: true,
			fullReconcile: true,
		}
		c.records[key] = rec
	}
	rec.lastUsed = now
	if rec.build != nil || (!rec.stale && rec.snapshot.State == StateReady) {
		res := claimResult{snapshot: rec.snapshot, place: rec.place, build: rec.build}
		c.mu.Unlock()
		return res
	}
	buildCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	rec.build = &rootBuild{cancel: cancel, done: make(chan struct{})}
	evicted := c.evictLocked(key)
	snapshot, place, build := rec.snapshot, rec.place, rec.build
	c.mu.Unlock()
	c.Trees.forgetUnusedPlaces(evicted)
	return claimResult{snapshot: snapshot, place: place, record: rec, build: build, context: buildCtx}
}

func (c *Catalog) publish(key string, rec *record, root Root, snapshot Snapshot, place placeStamp, buildErr error) Snapshot {
	c.mu.Lock()
	if rec == nil || rec.build == nil {
		c.mu.Unlock()
		return snapshot
	}
	if rec.released {
		rec.settle(errRootReleased)
		c.mu.Unlock()
		c.Trees.forgetUnusedPlaces([]string{root.Path, root.watchRoot()})
		return snapshot
	}
	if buildErr == nil && (rec.fullReconcile || len(rec.dirtyPaths) > 0 || !place.valid() || place != c.Trees.places.rootStamp(root)) {
		snapshot.Moving = true
	}
	if buildErr == nil && snapshot.Moving {
		// Waiters observe the moving generation. The changes that overtook the
		// walk stay pending, so the next pass reconciles only those paths.
		c.revision++
		snapshot.State = StateReady
		snapshot.Revision = c.revision
		snapshot.Refreshing = false
		snapshot.Moving = true
		snapshot.Epochs = nil
		rec.snapshot = snapshot
		rec.place = place
		rec.bytes = snapshot.retainedBytes()
		rec.stale = true
		rec.mustAdvanceRevision = true
	} else if buildErr != nil {
		if rec.snapshot.State != StateReady && !buildStopped(buildErr) {
			snapshot.State = StateFailed
			snapshot.Error = buildErr.Error()
			rec.snapshot = snapshot
		}
		rec.stale = true
		rec.fullReconcile = true
	} else {
		if !rec.mustAdvanceRevision && sameCatalogMaterial(rec.snapshot, snapshot) {
			snapshot.Revision = rec.snapshot.Revision
		} else {
			c.revision++
			snapshot.Revision = c.revision
		}
		snapshot.State = StateReady
		snapshot.Refreshing = false
		rec.snapshot = snapshot
		rec.place = place
		rec.bytes = snapshot.retainedBytes()
		rec.stale = false
		rec.mustAdvanceRevision = false
		rec.validatedAt = c.now()
	}
	rec.settle(buildErr)
	evicted := c.evictLocked(key)
	published := rec.snapshot
	c.mu.Unlock()
	c.Trees.forgetUnusedPlaces(evicted)
	return published
}

func sameCatalogMaterial(left, right Snapshot) bool {
	return left.State == StateReady && left.Revision != 0 &&
		slices.Equal(left.Roots, right.Roots) &&
		slices.Equal(left.Entries, right.Entries) &&
		maps.Equal(left.Epochs, right.Epochs)
}

func (c *Catalog) recentlyValidated(projectID string, root Root, maxAge time.Duration) bool {
	if c == nil || maxAge <= 0 {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	rec := c.records[rootKey(projectID, root)]
	return rec != nil && !rec.validatedAt.IsZero() && c.now().Sub(rec.validatedAt) < maxAge
}

// incompleteCoverageTTL bounds generation reuse without complete watcher coverage.
const incompleteCoverageTTL = 2 * time.Second

// CurrentSettled returns the last complete generation without waiting and
// reports whether it is settled. It starts the build of a cold or stale root.
func (c *Catalog) CurrentSettled(ctx context.Context, projectID string, roots []Root) (Snapshot, bool) {
	cleaned, err := c.cleanedRoots(roots)
	if err != nil {
		return Snapshot{State: StateFailed, Error: err.Error()}, false
	}
	current, settled, _ := c.currentSettlement(ctx, projectID, cleaned, placesNotAsked)
	return current, settled
}

func (c *Catalog) cleanedRoots(roots []Root) ([]Root, error) {
	if c == nil {
		return nil, errors.New("source catalog is nil")
	}
	return cleanRoots(roots)
}

// held returns what root's readers can have without a build: the published
// generation, or a warming one while cold, and whether a build is in flight.
func (c *Catalog) held(key string, root Root) Snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out Snapshot
	if rec := c.records[key]; rec != nil {
		out = rec.snapshot
		out.Refreshing = rec.build != nil
	}
	if out.State == "" {
		out.State = StateWarming
		out.Roots = []Root{root}
	}
	return out
}

// ObserveWithin returns the current generation, waiting at most grace for the
// build that brings it up to date; the bool reports whether it is settled. The
// build outlives the wait. An unsettled generation is the last complete one;
// without one, the error wraps the expired wait or the failure of the build.
func (c *Catalog) ObserveWithin(ctx context.Context, projectID string, roots []Root, grace time.Duration) (Snapshot, bool, error) {
	cleaned, err := c.cleanedRoots(roots)
	if err != nil {
		return Snapshot{State: StateFailed, Error: err.Error()}, false, err
	}
	joinCtx, cancel := context.WithTimeout(ctx, grace)
	defer cancel()
	placeState := c.Trees.places.resolveWithin(joinCtx, cleaned, c.Trees.resolvePhysicalDir, func(rootPath string, oldPhys, newPhys PhysicalDir) {
		notifyTreePlaceMoved(c.Trees, rootPath, oldPhys, newPhys)
	})
	current, settled, builds := c.currentSettlement(ctx, projectID, cleaned, placeState)
	if settled {
		return current, true, nil
	}
	joined, err := c.joinBuilds(joinCtx, projectID, cleaned, builds)
	if joined.State != StateReady {
		return joined, false, err
	}
	// The next build of a moving generation belongs to the next read.
	if err == nil && !joined.Moving {
		if current, settled, _ = c.currentSettlement(ctx, projectID, cleaned, placeState); settled {
			return current, true, nil
		}
	}
	return joined, false, nil
}

// Snapshot returns the generation for a caller that cannot go on without one: it
// waits as long as ctx allows and returns the error of a build that failed.
func (c *Catalog) Snapshot(ctx context.Context, projectID string, roots []Root) (Snapshot, error) {
	cleaned, err := c.cleanedRoots(roots)
	if err != nil {
		return Snapshot{}, err
	}
	return c.joinBuilds(ctx, projectID, cleaned, make([]*rootBuild, len(cleaned)))
}

// joinBuilds joins the build of each root, starting those a root needs and has
// none of yet. With an error it holds what each root had before.
func (c *Catalog) joinBuilds(ctx context.Context, projectID string, roots []Root, builds []*rootBuild) (Snapshot, error) {
	parts := make([]Snapshot, len(roots))
	errs := make([]error, len(roots))
	var wg sync.WaitGroup
	for i, root := range roots {
		build := builds[i]
		if build == nil {
			if parts[i], _, build = c.startBuild(ctx, projectID, root); build == nil {
				continue
			}
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			parts[i], errs[i] = c.joinBuild(ctx, projectID, root, build)
		}()
	}
	wg.Wait()
	if len(parts) == 1 {
		return parts[0], errs[0]
	}
	return combineSnapshots(roots, parts), errors.Join(errs...)
}

// currentSettlement reads the published generations and reports whether all of
// them are settled. It starts the build of each cold or stale root, returned in
// the order of roots, and marks a generation it finds overtaken for the next.
func (c *Catalog) currentSettlement(ctx context.Context, projectID string, roots []Root, placeState placeVerification) (Snapshot, bool, []*rootBuild) {
	parts := make([]Snapshot, len(roots))
	builds := make([]*rootBuild, len(roots))
	settled := true
	for i, root := range roots {
		// Asked before the generation is read: a delivery that ends in between
		// has marked it stale.
		rKey, wKey := c.recordPhysicalKeys(projectID, root)
		delivering := repochange.DeliveringByKey(wKey, rKey)
		part, place, build := c.startBuild(ctx, projectID, root)
		if build != nil {
			settled = false
			parts[i], builds[i] = c.held(rootKey(projectID, root), root), build
			continue
		}
		parts[i] = part
		switch placeState {
		case placesProven:
		case placesFailed:
			settled = false
		case placesNotAsked:
			if c.Trees.places.needsLinkCheck(root) {
				settled = false
				c.Trees.places.startCheck(root, c.Trees.resolvePhysicalDir, func(rootPath string, oldPhys, newPhys PhysicalDir) {
					notifyTreePlaceMoved(c.Trees, rootPath, oldPhys, newPhys)
				})
			}
		}
		rKey, wKey = c.recordPhysicalKeys(projectID, root)
		complete := repochange.CoverageByKey(c.Trees.places.watchRegistrationKey(root)).CompleteFor(wKey)
		epoch, ok := part.Epochs[root.ID]
		placeMoved := !place.valid() || place != c.Trees.places.rootStamp(root)
		if delivering || !ok || !repochange.EpochCurrentByKey(rKey, epoch) || placeMoved {
			// With complete coverage the watcher has delivered, or is delivering,
			// every change behind the advance; they decide what is reconciled.
			settled = false
			c.requestReconcile(projectID, root, !complete || placeMoved)
			continue
		}
		if !complete && !c.recentlyValidated(projectID, root, incompleteCoverageTTL) {
			settled = false
			c.requestReconcile(projectID, root, true)
		}
	}
	if len(parts) == 1 {
		return parts[0], settled, builds
	}
	return combineSnapshots(roots, parts), settled, builds
}

// reconcile brings root's generation up to the changes delivered so far. It is
// moving when a known change was still on its way as those were taken; a full
// walk reads that change from the disk.
func (c *Catalog) reconcile(ctx context.Context, rec *record, root Root, place placeStamp) (Snapshot, error) {
	delivering := repochange.Delivering(root.watchRoot(), root.Path)
	c.mu.Lock()
	if rec == nil || rec.released {
		c.mu.Unlock()
		return Snapshot{Roots: []Root{root}}, errRootReleased
	}
	base := rec.snapshot
	full := rec.fullReconcile || base.State != StateReady || !place.valid() || rec.place != place
	paths := make([]string, 0, len(rec.dirtyPaths))
	for p := range rec.dirtyPaths {
		paths = append(paths, p)
	}
	rec.dirtyPaths = nil
	rec.fullReconcile = false
	c.mu.Unlock()
	policy := c.Trees.policyFor(ctx, root.Path).forRoot(root)
	complete := repochange.CoverageByKey(c.Trees.places.watchRegistrationKey(root)).CompleteFor(c.Trees.places.watchPhysicalKey(root))
	if full || !complete {
		return c.build(ctx, []Root{root}, policy)
	}
	snapshot := base
	if len(paths) > 0 {
		var err error
		if snapshot, err = reconcilePaths(ctx, root, base, paths, policy); err != nil {
			return snapshot, err
		}
	}
	snapshot.Moving = delivering
	return snapshot, nil
}

func reconcilePaths(ctx context.Context, root Root, base Snapshot, changed []string, policy walkPolicy) (Snapshot, error) {
	paths, ok := reconciliationPaths(root, changed)
	if !ok {
		return buildSnapshot(ctx, []Root{root}, policy)
	}
	entries := make(map[string]Entry, len(base.Entries))
	for _, entry := range base.Entries {
		entries[entry.Path] = entry
	}
	reconciled := make(map[string]bool, len(paths))
	for _, rel := range paths {
		if err := nextMetadataEntry(ctx, filepath.Join(root.Path, filepath.FromSlash(rel))); err != nil {
			return Snapshot{}, err
		}
		if sandbox.ShouldSkipDir(rel, path.Base(rel)) || repochange.IsPrivatePath(filepath.Join(root.Path, filepath.FromSlash(rel))) {
			continue
		}
		// Ancestor checks reject replacements before descendant access.
		parts := strings.Split(rel, "/")
		for depth := 1; depth < len(parts); depth++ {
			parent := strings.Join(parts[:depth], "/")
			info, err := os.Lstat(filepath.Join(root.Path, filepath.FromSlash(parent)))
			if errors.Is(err, os.ErrNotExist) || (err == nil && !info.IsDir()) {
				rel = parent
				break
			}
			if err != nil {
				return Snapshot{}, err
			}
			entries[parent] = catalogEntry(root.ID, parent, info, root.Path)
		}
		covered := false
		for parent := rel; parent != "."; parent = path.Dir(parent) {
			if reconciled[parent] {
				covered = true
				break
			}
		}
		if covered {
			continue
		}
		if base.underBoundary(root.ID, rel) {
			// Unobserved descendants cannot change this generation.
			continue
		}
		reconciled[rel] = true
		removeCatalogSubtree(entries, base, root.ID, rel)
		abs := filepath.Join(root.Path, filepath.FromSlash(rel))
		info, err := os.Lstat(abs)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return Snapshot{}, err
		}
		if sandbox.ShouldSkipDir(rel, path.Base(rel)) {
			continue
		}
		entries[rel] = catalogEntry(root.ID, rel, info, root.Path)
		if !info.IsDir() {
			continue
		}
		subtree, err := buildSnapshot(ctx, []Root{{ID: root.ID, Path: abs}}, policy.under(rel))
		if err != nil {
			return Snapshot{}, err
		}
		if subtree.RootBoundary {
			bounded := entries[rel]
			bounded.Boundary = true
			entries[rel] = bounded
		}
		for _, entry := range subtree.Entries {
			entry.Path = path.Join(rel, entry.Path)
			entry.Parent = normalizeDir(path.Dir(entry.Path))
			entry.Depth = pathDepth(entry.Path)
			entries[entry.Path] = entry
		}
	}
	return snapshotFromEntries(root, entries), nil
}

func removeCatalogSubtree(entries map[string]Entry, base Snapshot, rootID, rel string) {
	pending := []string{rel}
	for len(pending) > 0 {
		current := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		delete(entries, current)
		for _, index := range base.children[entryKey(rootID, current)] {
			pending = append(pending, base.Entries[index].Path)
		}
	}
}

func reconciliationPaths(root Root, changed []string) ([]string, bool) {
	paths := make([]string, 0, len(changed))
	for _, p := range changed {
		if filepath.IsAbs(p) {
			var err error
			p, err = filepath.Rel(root.Path, p)
			if err != nil {
				return nil, false
			}
		}
		p = filepath.ToSlash(filepath.Clean(p))
		if p == "." || p == ".." || strings.HasPrefix(p, "../") {
			return nil, false
		}
		paths = append(paths, p)
	}
	sort.Strings(paths)
	out := paths[:0]
	for _, p := range paths {
		if len(out) > 0 && (p == out[len(out)-1] || strings.HasPrefix(p, out[len(out)-1]+"/")) {
			continue
		}
		out = append(out, p)
	}
	return out, true
}

func catalogEntry(rootID, rel string, info os.FileInfo, rootPath string) Entry {
	e := Entry{RootID: rootID, Path: rel, Parent: normalizeDir(path.Dir(rel)), Name: path.Base(rel),
		Depth: pathDepth(rel), IsDir: info.IsDir(), IsSymlink: info.Mode()&os.ModeSymlink != 0,
		Size: info.Size(), Mode: uint32(info.Mode()), Modified: info.ModTime().UTC()}
	abs := filepath.Join(rootPath, filepath.FromSlash(rel))
	if e.IsDir {
		e.IsVCSRoot = gitrepo.IsRoot(abs)
	}
	if e.IsSymlink {
		if target, err := os.Stat(abs); err == nil {
			e.TargetIsDir = target.IsDir()
		}
	}
	return e
}

func snapshotFromEntries(root Root, entries map[string]Entry) Snapshot {
	ordered := make([]Entry, 0, len(entries))
	for _, entry := range entries {
		ordered = append(ordered, entry)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Path < ordered[j].Path })
	return NewSnapshot([]Root{root}, ordered)
}
