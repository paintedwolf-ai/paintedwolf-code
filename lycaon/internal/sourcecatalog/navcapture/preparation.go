package navcapture

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/filekind"
)

type rowDedupKey struct {
	rootID    string
	path      string
	contentID string
	startByte int
	endByte   int
	name      string
}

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

// snapshotBuild owns ONE shared incremental capture pass per
// (ScopeID, ViewID, Revision, LanguageFamily). Attached ReachPreparation
// subscribers maintain incremental O(1)-per-file projected state accounted in
// CaptureIndex.activeBytes.
type snapshotBuild struct {
	bind            bool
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
	retainedBytes   int64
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
	releaseBuild := b.retainedBytes
	b.retainedBytes = 0
	subs := make([]*ReachPreparation, 0, len(b.subscribers))
	for sub := range b.subscribers {
		subs = append(subs, sub)
	}
	b.notifyLocked()
	b.mu.Unlock()

	if b.index != nil && releaseBuild > 0 {
		b.index.releaseActiveBytes(releaseBuild)
	}
	for _, sub := range subs {
		sub.invalidateCatchup()
	}
	b.cancel()
}

// ReachPreparation is one incremental selection view (target names, role,
// exclusions) attached to a shared snapshotBuild.
type ReachPreparation struct {
	eligible           func() int
	mu                 sync.Mutex
	build              *snapshotBuild
	req                ReachRequest
	normTargets        map[string]string
	excludePath        string
	excludeSubtree     string
	rows               []ReachRow
	rowsDirty          bool
	seenRows           map[rowDedupKey]struct{}
	seenFiles          map[string]struct{}
	visibleDecls       map[string]int
	analyzedFiles      int
	skippedFiles       int
	processedEligible  int
	skipReason         string
	quotaExceeded      bool
	retainedBytes      int64
	catchingUp         bool
	catchupInvalidated bool
	catchupCancel      context.CancelFunc
	done               chan struct{}
	unsubscribed       bool
}

// StartPreparation attaches an incremental selection view to ONE shared bounded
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
		req:            req,
		normTargets:    normalizeTargetNames(req.Language, req.TargetNames),
		excludePath:    filepath.ToSlash(strings.TrimSpace(req.ExcludePath)),
		excludeSubtree: strings.TrimSuffix(filepath.ToSlash(strings.TrimSpace(req.ExcludeSubtree)), "/"),
		seenRows:       make(map[rowDedupKey]struct{}),
		seenFiles:      make(map[string]struct{}),
		visibleDecls:   make(map[string]int),
		done:           make(chan struct{}),
	}

	sub.eligible = sync.OnceValue(func() int {
		return countRemainingEligible(sub.build.manifest.Files, family, req.ExcludeRootID, sub.excludePath, sub.excludeSubtree)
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
			idx.backgroundJoins++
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
		bind:            req.BindCalls,
		key:             key,
		scopeID:         manifestCopy.ScopeID,
		viewID:          manifestCopy.ViewID,
		revision:        manifestCopy.Revision,
		family:          family,
		invalidationGen: invalidationGen,
		manifest:        manifestCopy,
		index:           idx,
		analyzer:        req.Analyzer,
		maxFileBytes:    maxFileBytes,
		subscribers:     map[*ReachPreparation]struct{}{sub: {}},
		changed:         make(chan struct{}),
		done:            make(chan struct{}),
		cancel:          cancel,
	}
	sub.build = build
	idx.builds[key] = build
	idx.backgroundBuilds.Add(1)
	idx.mu.Unlock()

	go func() {
		<-build.done
		close(sub.done)
	}()

	if !idx.reserveActiveBytes(manifestBytes) {
		build.mu.Lock()
		build.partialWhy = "quota_cap"
		build.finished = true
		build.notifyLocked()
		build.mu.Unlock()
		close(build.done)
		cancel()
		return sub
	}
	build.mu.Lock()
	build.retainedBytes += manifestBytes
	build.mu.Unlock()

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
	lane := build.scopeID
	if lane == "" {
		lane = "navigation"
	}
	resources := []backgroundwork.Resource{backgroundwork.ResourceCPU}
	if allowIO {
		resources = append(resources, backgroundwork.ResourceIO)
	}
	release, err := idx.broker.Acquire(ctx, backgroundwork.Request{
		Key: "nav-catchup:" + build.key, Lane: lane, Priority: backgroundwork.PriorityProactive, Resources: resources,
	})
	if err != nil {
		return nil, false, true
	}
	defer release()
	missing = prior[:0]
	for _, cf := range prior {
		fenced = idx.ScopeInvalidationGen(build.scopeID) != build.invalidationGen
		if ctx.Err() != nil || fenced {
			return nil, fenced, ctx.Err() != nil
		}
		outcome := snapshotFileOutcome{file: cf.file, rel: cf.rel, lang: cf.lang, contentID: cf.contentID, skipped: cf.skipped, skipWhy: cf.skipWhy}
		if allowIO {
			outcome, fenced, canceled = idx.analyzeSnapshotItem(ctx, build, cf.file, cf.rel, cf.lang, build.maxFileBytes, build.analyzer)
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
	var release int64
	if fenced {
		p.catchupInvalidated = true
		p.skipReason = "scope_invalidated"
		release = p.retainedBytes
		p.retainedBytes = 0
		p.rows = nil
		p.seenRows = nil
		p.seenFiles = nil
		p.visibleDecls = nil
	} else if canceled && p.skipReason == "" {
		p.skipReason = "canceled"
	}
	b := p.build
	p.mu.Unlock()
	if b != nil && b.index != nil && release > 0 {
		b.index.releaseActiveBytes(release)
	}
	if b != nil {
		b.mu.Lock()
		b.notifyLocked()
		b.mu.Unlock()
	}
}

func (p *ReachPreparation) invalidateCatchup() {
	p.mu.Lock()
	p.catchupInvalidated = true
	p.catchingUp = false
	p.skipReason = "scope_invalidated"
	cancel := p.catchupCancel
	release := p.retainedBytes
	p.retainedBytes = 0
	p.rows = nil
	p.seenRows = nil
	p.seenFiles = nil
	p.visibleDecls = nil
	b := p.build
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if b != nil && b.index != nil && release > 0 {
		b.index.releaseActiveBytes(release)
	}
}

func (idx *CaptureIndex) runSnapshotBuild(ctx context.Context, build *snapshotBuild) {
	defer close(build.done)
	defer build.cancel()

	lane := build.scopeID
	if lane == "" {
		lane = "navigation"
	}
	release, err := idx.broker.Acquire(ctx, backgroundwork.Request{
		Key:       "nav:" + build.key,
		Lane:      lane,
		Priority:  backgroundwork.PriorityProactive,
		Resources: []backgroundwork.Resource{backgroundwork.ResourceCPU, backgroundwork.ResourceIO},
	})
	if err != nil {
		finishBuildCanceled(build, false)
		return
	}
	defer release()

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
		lang := strings.ToLower(strings.TrimSpace(file.Language))
		if lang == "" {
			if entry := filekind.GrammarForPath(rel); entry != nil {
				lang = strings.ToLower(entry.Name)
			}
		}
		if filekind.LanguageFamily(lang) != build.family {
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

	view := build.bindingView(ctx)
	if view != nil {
		defer view.close()
		ctx = context.WithValue(view.parser.FreshScope(ctx), bindingContextKey{}, view)
	}

	for _, item := range items {
		if ctx.Err() != nil || idx.ScopeInvalidationGen(build.scopeID) != build.invalidationGen {
			finishBuildCanceled(build, idx.ScopeInvalidationGen(build.scopeID) != build.invalidationGen)
			return
		}
		outcome, fenced, canceled := idx.analyzeSnapshotItem(ctx, build, item.file, item.rel, item.lang, build.maxFileBytes, build.analyzer)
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
		if !idx.reserveActiveBytes(metaBytes) {
			build.mu.Lock()
			build.partialWhy = "quota_cap"
			build.finished = true
			build.notifyLocked()
			build.mu.Unlock()
			return
		}

		// Do not acquire the index mutex under build.mu. A new subscriber
		// takes those locks in the opposite order.
		fenced = idx.ScopeInvalidationGen(build.scopeID) != build.invalidationGen
		build.mu.Lock()
		if build.closed || build.invalidated || fenced {
			build.invalidated = true
			build.completed = nil
			build.partialWhy = "scope_invalidated"
			build.finished = true
			build.notifyLocked()
			build.mu.Unlock()
			idx.releaseActiveBytes(metaBytes)
			return
		}
		build.completed = append(build.completed, meta)
		build.retainedBytes += metaBytes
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

	if view != nil {
		view.prepare(ctx, build, len(items), excludedFam)
		if ctx.Err() == nil {
			idx.recordFailure(build)
		}
	}
	build.mu.Lock()
	build.finished = true
	build.notifyLocked()
	build.mu.Unlock()
}

func finishBuildCanceled(build *snapshotBuild, fenced bool) {
	build.mu.Lock()
	var releaseBuild int64
	if fenced {
		build.invalidated = true
		build.completed = nil
		releaseBuild = build.retainedBytes
		build.retainedBytes = 0
		build.partialWhy = "scope_invalidated"
	} else if build.partialWhy == "" {
		build.partialWhy = "canceled"
	}
	build.finished = true
	build.notifyLocked()
	build.mu.Unlock()
	if build.index != nil && releaseBuild > 0 {
		build.index.releaseActiveBytes(releaseBuild)
	}
}

func (idx *CaptureIndex) analyzeSnapshotItem(
	ctx context.Context,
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
	size := file.Size
	if file.OverlayBytes != nil {
		size = int64(len(file.OverlayBytes))
	}
	if size > maxFileBytes {
		outcome.skipped = true
		outcome.skipWhy = "size_cap"
		return outcome, false, false
	}
	contentID, hasPin := pinnedContentIdentity(file)
	if !hasPin {
		outcome.skipped = true
		outcome.skipWhy = "missing_pin"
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
	miss := false
	captured, parseErr := idx.lookupOrParse(ctx, build.invalidationGen, key, func(readCtx context.Context) ([]byte, error) { miss = true; return reader(readCtx) }, analyzer)
	if parseErr != nil {
		if errors.Is(parseErr, ErrScopeInvalidated) || idx.ScopeInvalidationGen(build.scopeID) != build.invalidationGen {
			return outcome, true, false
		}
		if ctx.Err() != nil {
			return outcome, false, true
		}
		outcome.skipped = true
		switch {
		case errors.Is(parseErr, ErrStalePin):
			outcome.skipWhy = "stale_pin"
		case errors.Is(parseErr, ErrSizeCapExceeded):
			outcome.skipWhy = "size_cap"
		default:
			outcome.skipWhy = "missing_pin"
		}
		return outcome, false, false
	}
	if captured.ParseIncomplete || captured.ParseFailed {
		outcome.skipped = true
		outcome.skipWhy = "parse_failure"
		return outcome, false, false
	}
	if view, _ := ctx.Value(bindingContextKey{}).(*bindingView); view != nil {
		view.completeInput(ctx, build, key, lang, reader, miss)
	}
	outcome.capture = captured
	return outcome, false, false
}
