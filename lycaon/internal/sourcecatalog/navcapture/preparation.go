package navcapture

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/filekind"
)

type snapshotFileOutcome struct {
	file      PinnedFile
	rel       string
	lang      string
	contentID string
	capture   FileCapture
	skipped   bool
	skipWhy   string
}

// completedBuildFile retains only lightweight per-file metadata (no FileCapture
// slices) so late subscribers can replay from the bounded LRU cache without
// holding full captures outside the byte budget.
type completedBuildFile struct {
	file      PinnedFile
	rel       string
	lang      string
	contentID string
	skipped   bool
	skipWhy   string
}

// snapshotBuild owns one shared incremental capture pass per
// (ScopeID, ViewID, Revision, LanguageFamily). Attached ReachPreparation
// subscribers maintain incremental O(1)-per-file projected state accounted in
// CaptureIndex.activeBytes.
type snapshotBuild struct {
	mu              sync.Mutex
	key             string
	scopeID         string
	viewID          string
	revision        uint64
	family          string
	invalidationGen uint64
	manifest        CaptureManifest
	index           *CaptureIndex
	analyzer        CaptureAnalyzer
	maxFileBytes    int64
	subscribers     map[*ReachPreparation]struct{}
	generation      uint64
	completed       []completedBuildFile
	retained        *retention
	excludedFam     int
	eligibleTot     int
	finished        bool
	invalidated     bool
	partialWhy      string
	changed         chan struct{}
	done            chan struct{}
	cancel          context.CancelFunc
	closed          bool
}

func (b *snapshotBuild) notifyLocked() {
	b.generation++
	close(b.changed)
	b.changed = make(chan struct{})
}

func (b *snapshotBuild) invalidate() {
	b.mu.Lock()
	b.invalidated = true
	b.closed = true
	b.partialWhy = "scope_invalidated"
	b.completed = nil
	subs := make([]*ReachPreparation, 0, len(b.subscribers))
	for sub := range b.subscribers {
		subs = append(subs, sub)
	}
	b.notifyLocked()
	b.mu.Unlock()

	b.retained.release()
	for _, sub := range subs {
		sub.invalidateCatchup()
	}
	b.cancel()
}

// ReachPreparation is one incremental selection view (target names, role,
// exclusions) attached to a shared snapshotBuild.
type ReachPreparation struct {
	reachSelection
	eligible           func() int
	mu                 sync.Mutex
	build              *snapshotBuild
	req                ReachRequest
	excludePath        string
	excludeSubtree     string
	rowsDirty          bool
	analyzedFiles      int
	skippedFiles       int
	processedEligible  int
	skipReason         string
	quotaExceeded      bool
	retained           *retention
	catchingUp         bool
	catchupInvalidated bool
	catchupCancel      context.CancelFunc
	done               chan struct{}
	unsubscribed       bool
}

// StartPreparation attaches an incremental selection view to one shared bounded
// background snapshot build keyed by (ScopeID, ViewID, Revision, LanguageFamily).
// Late subscribers catch up asynchronously under bounded background admission
// without delaying the subscribing foreground call.
func (idx *CaptureIndex) StartPreparation(ctx context.Context, req ReachRequest) *ReachPreparation {
	role := req.Role
	if role == "" {
		role = ReachRoleCall
	}
	req.Role = role
	family := filekind.LanguageFamily(req.Language)
	key := snapshotBuildKey(req.Manifest, family)
	maxFileBytes := req.MaxFileBytes
	if maxFileBytes <= 0 {
		maxFileBytes = defaultCaptureMaxFileBytes
	}

	sub := &ReachPreparation{
		reachSelection: newReachSelection(role, normalizeTargetNames(req.Language, req.TargetNames)),
		req:            req,
		excludePath:    filepath.ToSlash(strings.TrimSpace(req.ExcludePath)),
		excludeSubtree: strings.TrimSuffix(filepath.ToSlash(strings.TrimSpace(req.ExcludeSubtree)), "/"),
		retained:       idx.newRetention(),
		done:           make(chan struct{}),
	}

	// The count outlives the subscribing call.
	countCtx := context.WithoutCancel(ctx)
	sub.eligible = sync.OnceValue(func() int {
		return countRemainingEligible(countCtx, sub.build.manifest.Files, family, req.ExcludeRootID, sub.excludePath, sub.excludeSubtree)
	})
	req.addExcludedDeclarations(sub.visibleDecls, sub.normTargets)
	sub.req.ExcludedDeclarations = nil

	idx.mu.Lock()
	invalidationGen := idx.scopeInvalidationGens[req.Manifest.ScopeID]
	build := idx.builds[key]
	if build != nil {
		build.mu.Lock()
		if !build.closed && !build.invalidated && build.invalidationGen == invalidationGen {
			sub.build = build
			prior := append([]completedBuildFile(nil), build.completed...)
			if len(prior) > 0 {
				sub.catchingUp = true
			}
			build.subscribers[sub] = struct{}{}
			build.mu.Unlock()
			idx.mu.Unlock()

			catchupCtx, catchupCancel := context.WithCancel(context.WithoutCancel(ctx))
			sub.mu.Lock()
			sub.catchupCancel = catchupCancel
			sub.mu.Unlock()
			go idx.runLateSubscriberCatchup(catchupCtx, build, sub, prior)
			return sub
		}
		build.mu.Unlock()
	}

	buildCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	manifestCopy := req.Manifest
	manifestCopy.Files = append([]PinnedFile(nil), req.Manifest.Files...)
	manifestBytes := manifestRetainedBytes(manifestCopy)

	build = &snapshotBuild{
		key:             key,
		scopeID:         manifestCopy.ScopeID,
		viewID:          manifestCopy.ViewID,
		revision:        manifestCopy.Revision,
		family:          family,
		invalidationGen: invalidationGen,
		manifest:        manifestCopy,
		index:           idx,
		retained:        idx.newRetention(),
		analyzer:        req.Analyzer,
		maxFileBytes:    maxFileBytes,
		subscribers:     map[*ReachPreparation]struct{}{sub: {}},
		changed:         make(chan struct{}),
		done:            make(chan struct{}),
		cancel:          cancel,
	}
	sub.build = build
	// Charge the manifest before anyone can find the build, so whoever ends it
	// returns the whole amount.
	if !build.retained.growLocked(manifestBytes) {
		idx.mu.Unlock()
		build.partialWhy = "quota_cap"
		build.finished = true
		close(build.done)
		close(sub.done)
		cancel()
		return sub
	}
	idx.builds[key] = build
	idx.backgroundBuilds.Add(1)
	idx.mu.Unlock()

	go func() {
		<-build.done
		close(sub.done)
	}()
	go idx.runSnapshotBuild(buildCtx, build)
	return sub
}

func (idx *CaptureIndex) runLateSubscriberCatchup(
	ctx context.Context,
	build *snapshotBuild,
	sub *ReachPreparation,
	prior []completedBuildFile,
) {
	defer close(sub.done)
	if len(prior) > 0 {
		// The active build may hold the only I/O slot while waiting for a
		// later file. Replay warm captures independently under CPU admission.
		missing, fenced, canceled := idx.replayCaptures(ctx, build, sub, prior, false)
		if !fenced && !canceled && len(missing) > 0 {
			_, fenced, canceled = idx.replayCaptures(ctx, build, sub, missing, true)
		}
		sub.finishCatchup(fenced, canceled)
		if fenced || canceled {
			return
		}
	}
	select {
	case <-build.done:
	case <-ctx.Done():
	}
}

// prior is a private copy of the metadata taken when the subscriber joined.
// Reuse it for evicted files instead of retaining another list or file bytes.
func (idx *CaptureIndex) replayCaptures(ctx context.Context, build *snapshotBuild, sub *ReachPreparation, prior []completedBuildFile, allowIO bool) (missing []completedBuildFile, fenced, canceled bool) {
	permit, err := build.admit(ctx, "nav-catchup:")
	if err != nil {
		return nil, false, true
	}
	defer permit.drop()
	missing = prior[:0]
	for _, cf := range prior {
		fenced = idx.ScopeInvalidationGen(build.scopeID) != build.invalidationGen
		if ctx.Err() != nil || fenced {
			return nil, fenced, ctx.Err() != nil
		}
		outcome := snapshotFileOutcome{file: cf.file, rel: cf.rel, lang: cf.lang, contentID: cf.contentID, skipped: cf.skipped, skipWhy: cf.skipWhy}
		if allowIO {
			outcome, fenced, canceled = idx.analyzeSnapshotItem(ctx, permit, build, cf.file, cf.rel, cf.lang, build.maxFileBytes, build.analyzer)
			if fenced || canceled {
				return nil, fenced, canceled
			}
		} else if !cf.skipped {
			key := captureCacheKey{scopeID: build.scopeID, rootPath: cleanAbs(cf.file.RootPath), relPath: cf.rel, contentID: cf.contentID}
			cached, hit, err := idx.lookupCached(build.invalidationGen, key)
			if err != nil {
				return nil, true, false
			}
			if !hit {
				missing = append(missing, cf)
				continue
			}
			outcome.capture = cached
		}
		sub.applyOutcome(outcome)
		build.mu.Lock()
		build.notifyLocked()
		build.mu.Unlock()
	}
	return missing, false, false
}

func (p *ReachPreparation) finishCatchup(fenced, canceled bool) {
	p.mu.Lock()
	p.catchingUp = false
	if fenced {
		p.catchupInvalidated = true
		p.skipReason = "scope_invalidated"
		p.dropRowsLocked()
	} else if canceled && p.skipReason == "" {
		p.skipReason = "canceled"
	}
	p.mu.Unlock()
	p.build.mu.Lock()
	p.build.notifyLocked()
	p.build.mu.Unlock()
}

// dropRowsLocked gives up everything this selection view retains.
func (p *ReachPreparation) dropRowsLocked() {
	p.rows = nil
	p.seenRows = nil
	p.seenFiles = nil
	p.visibleDecls = nil
	p.retained.release()
}

func (p *ReachPreparation) invalidateCatchup() {
	p.mu.Lock()
	p.catchupInvalidated = true
	p.catchingUp = false
	p.skipReason = "scope_invalidated"
	cancel := p.catchupCancel
	p.dropRowsLocked()
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (idx *CaptureIndex) runSnapshotBuild(ctx context.Context, build *snapshotBuild) {
	defer close(build.done)
	defer build.cancel()

	permit, err := build.admit(ctx, "nav:")
	if err != nil {
		finishBuildCanceled(build, false)
		return
	}
	defer permit.drop()

	type workItem struct {
		file PinnedFile
		rel  string
		lang string
	}
	var items []workItem
	excludedFam := 0
	for _, file := range build.manifest.Files {
		rel := filepath.ToSlash(strings.TrimSpace(file.Path))
		if rel == "" {
			continue
		}
		lang, eligible := classifyReachFile(ctx, file, rel, build.family)
		if !eligible {
			excludedFam++
			continue
		}
		items = append(items, workItem{file: file, rel: rel, lang: lang})
	}

	build.mu.Lock()
	build.excludedFam = excludedFam
	build.eligibleTot = len(items)
	if !build.manifest.Enumerated && build.partialWhy == "" {
		build.partialWhy = defaultPartialReason(build.manifest.IncompleteReason, "manifest_incomplete")
	}
	build.mu.Unlock()

	for _, item := range items {
		if ctx.Err() != nil || idx.ScopeInvalidationGen(build.scopeID) != build.invalidationGen {
			finishBuildCanceled(build, idx.ScopeInvalidationGen(build.scopeID) != build.invalidationGen)
			return
		}
		outcome, fenced, canceled := idx.analyzeSnapshotItem(ctx, permit, build, item.file, item.rel, item.lang, build.maxFileBytes, build.analyzer)
		if fenced || canceled {
			finishBuildCanceled(build, fenced)
			return
		}

		meta := completedBuildFile{
			file:      outcome.file,
			rel:       outcome.rel,
			lang:      outcome.lang,
			contentID: outcome.contentID,
			skipped:   outcome.skipped,
			skipWhy:   outcome.skipWhy,
		}
		metaBytes := int64(96 + len(meta.rel) + len(meta.lang) + len(meta.contentID) + len(meta.skipWhy))
		if !build.retained.grow(metaBytes) {
			build.mu.Lock()
			if !build.closed {
				build.partialWhy = "quota_cap"
			}
			build.finished = true
			build.notifyLocked()
			build.mu.Unlock()
			return
		}

		// Do not acquire the index mutex under build.mu. A new subscriber
		// takes those locks in the opposite order.
		if idx.ScopeInvalidationGen(build.scopeID) != build.invalidationGen {
			finishBuildCanceled(build, true)
			return
		}
		build.mu.Lock()
		if build.closed {
			build.finished = true
			build.notifyLocked()
			build.mu.Unlock()
			return
		}
		build.completed = append(build.completed, meta)
		subs := make([]*ReachPreparation, 0, len(build.subscribers))
		for sub := range build.subscribers {
			subs = append(subs, sub)
		}
		build.mu.Unlock()

		for _, sub := range subs {
			sub.applyOutcome(outcome)
		}

		build.mu.Lock()
		build.notifyLocked()
		build.mu.Unlock()
	}

	build.mu.Lock()
	build.finished = true
	build.notifyLocked()
	build.mu.Unlock()
}

func finishBuildCanceled(build *snapshotBuild, fenced bool) {
	build.mu.Lock()
	if fenced {
		build.invalidated = true
		build.completed = nil
		build.partialWhy = "scope_invalidated"
	} else if build.partialWhy == "" {
		build.partialWhy = "canceled"
	}
	build.finished = true
	build.notifyLocked()
	build.mu.Unlock()
	if fenced {
		build.retained.release()
	}
}

func (idx *CaptureIndex) analyzeSnapshotItem(
	ctx context.Context,
	permit *preparationPermit,
	build *snapshotBuild,
	file PinnedFile,
	rel, lang string,
	maxFileBytes int64,
	analyzer CaptureAnalyzer,
) (outcome snapshotFileOutcome, fenced, canceled bool) {
	outcome = snapshotFileOutcome{
		file: file,
		rel:  rel,
		lang: lang,
	}
	if file.Withheld {
		outcome.skipped = true
		outcome.skipWhy = reasonPathRule
		return outcome, false, false
	}
	size := file.Size
	if file.OverlayBytes != nil {
		size = int64(len(file.OverlayBytes))
	}
	if size > maxFileBytes {
		outcome.skipped = true
		outcome.skipWhy = "size_cap"
		return outcome, false, false
	}
	contentID, pinErr := pinnedContentIdentity(file)
	if pinErr != "" {
		outcome.skipped = true
		outcome.skipWhy = pinErr
		return outcome, false, false
	}
	outcome.contentID = contentID
	if analyzer == nil {
		outcome.skipped = true
		outcome.skipWhy = "analyzer_unavailable"
		return outcome, false, false
	}
	reader, ok := verifiedPinnedReader(file, rel, maxFileBytes)
	if !ok {
		outcome.skipped = true
		outcome.skipWhy = "missing_pin"
		return outcome, false, false
	}
	key := captureCacheKey{
		scopeID:   build.scopeID,
		rootPath:  cleanAbs(file.RootPath),
		relPath:   rel,
		contentID: outcome.contentID,
	}
	captured, parseErr := idx.lookupOrParse(ctx, permit, build.invalidationGen, key, reader, analyzer)
	if parseErr != nil {
		if errors.Is(parseErr, ErrScopeInvalidated) || idx.ScopeInvalidationGen(build.scopeID) != build.invalidationGen {
			return outcome, true, false
		}
		if ctx.Err() != nil || permit.release == nil {
			return outcome, false, true
		}
		outcome.skipped = true
		outcome.skipWhy = classifyCaptureError(parseErr)
		return outcome, false, false
	}
	if captured.ParseIncomplete || captured.ParseFailed {
		outcome.skipped = true
		outcome.skipWhy = "parse_failure"
		return outcome, false, false
	}
	outcome.capture = captured
	return outcome, false, false
}
