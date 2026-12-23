package navcapture

import (
	"context"
	"sync"

	"github.com/lycaon/lycaon/internal/filekind"
)

// completedBuildFile is what a build keeps of a file it settled, so late
// subscribers can replay it from the bounded cache without holding captures
// outside the byte budget. skip is empty for a file that was analyzed.
type completedBuildFile struct {
	eligibleFile
	contentID string
	skip      PartialReason
}

type snapshotFileOutcome struct {
	completedBuildFile
	capture FileCapture
}

// snapshotBuild owns one shared incremental capture pass per
// (ScopeID, ViewID, Revision, LanguageFamily). Attached ReachPreparation
// subscribers maintain incremental O(1)-per-file projected state accounted in
// CaptureIndex.activeBytes.
type snapshotBuild struct {
	mu           sync.Mutex
	key          string
	scopeID      string
	family       string
	manifest     CaptureManifest
	index        *CaptureIndex
	analyzer     CaptureAnalyzer
	maxFileBytes int64
	subscribers  map[*ReachPreparation]struct{}
	generation   uint64
	completed    []completedBuildFile
	retained     *retention
	finished     bool
	partialWhy   PartialReason
	changed      chan struct{}
	done         chan struct{}
	cancel       context.CancelFunc
	closed       bool
}

func (b *snapshotBuild) notifyLocked() {
	b.generation++
	close(b.changed)
	b.changed = make(chan struct{})
}

// ReachPreparation is one incremental selection view (target names and
// exclusions) attached to a shared snapshotBuild.
type ReachPreparation struct {
	reachSelection
	eligible      func() int
	mu            sync.Mutex
	build         *snapshotBuild
	req           ReachRequest
	exclude       reachExclusion
	rowsDirty     bool
	analyzedFiles int
	skippedFiles  int
	skipReason    PartialReason
	quotaExceeded bool
	retained      *retention
	catchingUp    bool
	catchupCancel context.CancelFunc
	done          chan struct{}
	unsubscribed  bool
}

// StartPreparation attaches an incremental selection view to one shared bounded
// background snapshot build keyed by (ScopeID, ViewID, Revision, LanguageFamily).
// Late subscribers catch up asynchronously under bounded background admission
// without delaying the subscribing foreground call.
func (idx *CaptureIndex) StartPreparation(ctx context.Context, req ReachRequest) *ReachPreparation {
	family := filekind.LanguageFamily(req.Language)
	key := snapshotBuildKey(req.Manifest, family)

	sub := &ReachPreparation{
		reachSelection: newReachSelection(normalizeTargetNames(req.Language, req.TargetNames)),
		req:            req,
		exclude:        req.exclusion(),
		retained:       idx.newRetention(),
		done:           make(chan struct{}),
	}

	sub.eligible = sync.OnceValue(func() int {
		return len(sub.build.manifest.eligibleFiles(family, sub.exclude))
	})
	req.addExcludedDeclarations(sub.visibleDecls, sub.normTargets)
	sub.req.ExcludedDeclarations = nil

	idx.mu.Lock()
	build := idx.builds[key]
	if build != nil {
		build.mu.Lock()
		if !build.closed {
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
		key:          key,
		scopeID:      manifestCopy.ScopeID,
		family:       family,
		manifest:     manifestCopy,
		index:        idx,
		retained:     idx.newRetention(),
		analyzer:     req.Analyzer,
		maxFileBytes: req.maxFileBytes(),
		subscribers:  map[*ReachPreparation]struct{}{sub: {}},
		changed:      make(chan struct{}),
		done:         make(chan struct{}),
		cancel:       cancel,
	}
	sub.build = build
	// Charge the manifest before anyone can find the build, so whoever ends it
	// returns the whole amount.
	if !build.retained.growLocked(manifestBytes) {
		idx.mu.Unlock()
		build.partialWhy = ReasonQuotaCap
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
		missing, canceled := idx.replayCaptures(ctx, build, sub, prior, false)
		if !canceled && len(missing) > 0 {
			_, canceled = idx.replayCaptures(ctx, build, sub, missing, true)
		}
		sub.finishCatchup(canceled)
		if canceled {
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
func (idx *CaptureIndex) replayCaptures(ctx context.Context, build *snapshotBuild, sub *ReachPreparation, prior []completedBuildFile, allowIO bool) (missing []completedBuildFile, canceled bool) {
	permit, err := build.admit(ctx, "nav-catchup:")
	if err != nil {
		return nil, true
	}
	defer permit.drop()
	missing = prior[:0]
	for _, cf := range prior {
		if ctx.Err() != nil {
			return nil, true
		}
		outcome := snapshotFileOutcome{completedBuildFile: cf}
		if allowIO {
			outcome, canceled = idx.analyzeSnapshotItem(ctx, permit, build, cf.eligibleFile)
			if canceled {
				return nil, true
			}
		} else if cf.skip == "" {
			cached, hit := idx.lookupCached(captureKey(build.scopeID, cf.eligibleFile, cf.contentID))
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
	return missing, false
}

func (p *ReachPreparation) finishCatchup(canceled bool) {
	p.mu.Lock()
	p.catchingUp = false
	if canceled {
		p.skipReason = p.skipReason.or(ReasonCanceled)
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

func (idx *CaptureIndex) runSnapshotBuild(ctx context.Context, build *snapshotBuild) {
	defer close(build.done)
	defer build.cancel()

	permit, err := build.admit(ctx, "nav:")
	if err != nil {
		finishBuildCanceled(build)
		return
	}
	defer permit.drop()

	for _, item := range build.manifest.eligibleFiles(build.family, reachExclusion{}) {
		if ctx.Err() != nil {
			finishBuildCanceled(build)
			return
		}
		outcome, canceled := idx.analyzeSnapshotItem(ctx, permit, build, item)
		if canceled {
			finishBuildCanceled(build)
			return
		}
		meta := outcome.completedBuildFile
		metaBytes := int64(96 + len(meta.rel) + len(meta.lang) + len(meta.contentID) + len(meta.skip))
		if !build.retained.grow(metaBytes) {
			build.mu.Lock()
			if !build.closed {
				build.partialWhy = ReasonQuotaCap
			}
			build.finished = true
			build.notifyLocked()
			build.mu.Unlock()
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

func finishBuildCanceled(build *snapshotBuild) {
	build.mu.Lock()
	build.partialWhy = build.partialWhy.or(ReasonCanceled)
	build.finished = true
	build.notifyLocked()
	build.mu.Unlock()
}

func (idx *CaptureIndex) analyzeSnapshotItem(ctx context.Context, permit *preparationPermit, build *snapshotBuild, item eligibleFile) (outcome snapshotFileOutcome, canceled bool) {
	outcome.eligibleFile = item
	outcome.contentID, outcome.skip = item.file.pinnedIdentity(build.maxFileBytes)
	if outcome.skip != "" {
		return outcome, false
	}
	captured, err := idx.lookupOrParse(ctx, permit, captureKey(build.scopeID, item, outcome.contentID),
		verifiedPinnedReader(item.file, item.rel, build.maxFileBytes), build.analyzer)
	switch {
	case err != nil && (ctx.Err() != nil || permit.release == nil):
		return outcome, true
	case err != nil:
		outcome.skip = captureErrorReason(err)
	case captured.ParseFailed:
		outcome.skip = ReasonParseFailure
	default:
		outcome.capture = captured
	}
	return outcome, false
}
