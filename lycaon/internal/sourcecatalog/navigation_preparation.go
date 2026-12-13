package sourcecatalog

import (
	"context"
	"path/filepath"
	"sort"
	"strconv"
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
	mu            sync.Mutex
	key           string
	scopeID       string
	viewID        string
	revision      uint64
	family        string
	epoch         uint64
	manifest      CaptureManifest
	index         *CaptureIndex
	analyzer      CaptureAnalyzer
	maxFileBytes  int64
	subscribers   map[*ReachPreparation]struct{}
	generation    uint64
	completed     []completedBuildFile
	retainedBytes int64
	excludedFam   int
	eligibleTot   int
	finished      bool
	invalidated   bool
	partialWhy    string
	changed       chan struct{}
	done          chan struct{}
	cancel        context.CancelFunc
	closed        bool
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

	idx.mu.Lock()
	epoch := idx.scopeEpochs[req.Manifest.ScopeID]
	build := idx.builds[key]
	if build != nil {
		build.mu.Lock()
		if !build.closed && !build.invalidated && build.epoch == epoch {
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
		viewID:       manifestCopy.ViewID,
		revision:     manifestCopy.Revision,
		family:       family,
		epoch:        epoch,
		manifest:     manifestCopy,
		index:        idx,
		analyzer:     req.Analyzer,
		maxFileBytes: maxFileBytes,
		subscribers:  map[*ReachPreparation]struct{}{sub: {}},
		changed:      make(chan struct{}),
		done:         make(chan struct{}),
		cancel:       cancel,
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
		lane := build.scopeID
		if lane == "" {
			lane = "navigation"
		}
		release, err := idx.broker.Acquire(ctx, backgroundwork.Request{
			Key:       "nav-catchup:" + build.key,
			Lane:      lane,
			Priority:  backgroundwork.PriorityProactive,
			Resources: []backgroundwork.Resource{backgroundwork.ResourceCPU, backgroundwork.ResourceIO},
		})
		if err != nil {
			sub.finishCatchup(false, true)
			return
		}
		for _, cf := range prior {
			if ctx.Err() != nil || idx.scopeEpoch(build.scopeID) != build.epoch {
				release()
				sub.finishCatchup(idx.scopeEpoch(build.scopeID) != build.epoch, ctx.Err() != nil)
				return
			}
			var outcome snapshotFileOutcome
			if cf.skipped {
				outcome = snapshotFileOutcome{
					file: cf.file, rel: cf.rel, lang: cf.lang, contentID: cf.contentID,
					skipped: true, skipWhy: cf.skipWhy,
				}
			} else {
				var fenced, canceled bool
				outcome, fenced, canceled = idx.analyzeSnapshotItem(ctx, build, cf.file, cf.rel, cf.lang, build.maxFileBytes, build.analyzer)
				if fenced || canceled {
					release()
					sub.finishCatchup(fenced, canceled)
					return
				}
			}
			sub.applyOutcome(outcome)
			build.mu.Lock()
			build.notifyLocked()
			build.mu.Unlock()
		}
		release()
		sub.finishCatchup(false, false)
	}
	select {
	case <-build.done:
	case <-ctx.Done():
	}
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

	for _, item := range items {
		if ctx.Err() != nil || idx.scopeEpoch(build.scopeID) != build.epoch {
			finishBuildCanceled(build, idx.scopeEpoch(build.scopeID) != build.epoch)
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

		build.mu.Lock()
		if build.invalidated || idx.scopeEpoch(build.scopeID) != build.epoch {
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
	captured, parseErr := idx.lookupOrParse(ctx, key, reader, analyzer)
	if parseErr != nil {
		if parseErr == ErrScopeInvalidated || idx.scopeEpoch(build.scopeID) != build.epoch {
			return outcome, true, false
		}
		if ctx.Err() != nil {
			return outcome, false, true
		}
		outcome.skipped = true
		switch parseErr {
		case ErrStalePin:
			outcome.skipWhy = "stale_pin"
		case ErrSizeCapExceeded:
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
	outcome.capture = captured
	return outcome, false, false
}

// applyOutcome incrementally folds one completed file's captures into this
// subscriber's bounded retained state.
func (p *ReachPreparation) applyOutcome(o snapshotFileOutcome) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.unsubscribed || p.catchupInvalidated {
		return
	}
	if isExcludedFile(o.file.RootID, o.rel, p.req.ExcludeRootID, p.excludePath, p.excludeSubtree) {
		return
	}
	p.processedEligible++
	if o.skipped {
		p.skippedFiles++
		if p.skipReason == "" {
			p.skipReason = o.skipWhy
		}
		return
	}
	if p.quotaExceeded {
		p.skippedFiles++
		return
	}

	effectiveLang := o.capture.Language
	if effectiveLang == "" {
		effectiveLang = o.lang
	}
	for _, def := range o.capture.Definitions {
		normDef := filekind.NormalizeIdentifier(effectiveLang, def.Name)
		if _, wanted := p.normTargets[normDef]; wanted {
			p.visibleDecls[normDef]++
		}
	}

	var addedRows []ReachRow
	switch p.req.Role {
	case ReachRoleCall:
		for _, call := range o.capture.Calls {
			normCall := filekind.NormalizeIdentifier(effectiveLang, call.Name)
			matched, wanted := p.normTargets[normCall]
			if !wanted {
				continue
			}
			dk := rowDedupKey{
				rootID:    o.file.RootID,
				path:      o.rel,
				contentID: o.contentID,
				startByte: call.StartByte,
				endByte:   call.EndByte,
				name:      call.Name,
			}
			if _, dup := p.seenRows[dk]; dup {
				continue
			}
			row := ReachRow{
				RootID:      o.file.RootID,
				Path:        o.rel,
				Line:        call.Line,
				StartByte:   call.StartByte,
				EndByte:     call.EndByte,
				Name:        call.Name,
				Language:    effectiveLang,
				MatchedName: matched,
			}
			rowBytes := reachRowBytes(row)
			if p.build != nil && p.build.index != nil && !p.build.index.reserveActiveBytes(rowBytes) {
				p.quotaExceeded = true
				p.skippedFiles++
				if p.skipReason == "" {
					p.skipReason = "quota_cap"
				}
				return
			}
			p.retainedBytes += rowBytes
			p.seenRows[dk] = struct{}{}
			p.seenFiles[o.file.RootID+"\x00"+o.rel] = struct{}{}
			addedRows = append(addedRows, row)
		}
	case ReachRoleDefinition:
		for _, def := range o.capture.Definitions {
			normDef := filekind.NormalizeIdentifier(effectiveLang, def.Name)
			matched, wanted := p.normTargets[normDef]
			if !wanted {
				continue
			}
			dk := rowDedupKey{
				rootID:    o.file.RootID,
				path:      o.rel,
				contentID: o.contentID,
				startByte: def.StartByte,
				endByte:   def.EndByte,
				name:      def.Name,
			}
			if _, dup := p.seenRows[dk]; dup {
				continue
			}
			line := def.NameLine
			if line <= 0 {
				line = def.FirstLine
			}
			row := ReachRow{
				RootID:      o.file.RootID,
				Path:        o.rel,
				Line:        line,
				StartByte:   def.StartByte,
				EndByte:     def.EndByte,
				Name:        def.Name,
				Language:    effectiveLang,
				MatchedName: matched,
			}
			rowBytes := reachRowBytes(row)
			if p.build != nil && p.build.index != nil && !p.build.index.reserveActiveBytes(rowBytes) {
				p.quotaExceeded = true
				p.skippedFiles++
				if p.skipReason == "" {
					p.skipReason = "quota_cap"
				}
				return
			}
			p.retainedBytes += rowBytes
			p.seenRows[dk] = struct{}{}
			p.seenFiles[o.file.RootID+"\x00"+o.rel] = struct{}{}
			addedRows = append(addedRows, row)
		}
	}

	p.analyzedFiles++
	if len(addedRows) > 0 {
		p.rows = append(p.rows, addedRows...)
		p.rowsDirty = true
	}
}

// Snapshot returns the current atomic generation projected for this subscriber
// without rescanning previously processed files. A late subscriber stays
// partial until its own asynchronous catch-up finishes.
func (p *ReachPreparation) Snapshot() ReachResult {
	b := p.build
	b.mu.Lock()
	gen := b.generation
	invalidated := b.invalidated
	finished := b.finished
	excludedFam := b.excludedFam
	partialWhy := b.partialWhy
	enumerated := b.manifest.Enumerated
	b.mu.Unlock()

	p.mu.Lock()
	subInvalidated := p.catchupInvalidated
	catchingUp := p.catchingUp
	if p.rowsDirty {
		sortReachRows(p.rows)
		p.rowsDirty = false
	}
	var rowsCopy []ReachRow
	if len(p.rows) > 0 {
		rowsCopy = append([]ReachRow(nil), p.rows...)
	}
	distinctFiles := len(p.seenFiles)
	distinctSites := len(p.rows)
	analyzedFiles := p.analyzedFiles
	skippedFiles := p.skippedFiles
	processedEligible := p.processedEligible
	skipReason := partialWhy
	if skipReason == "" {
		skipReason = p.skipReason
	}
	visibleCopy := make(map[string]int, len(p.visibleDecls))
	for k, v := range p.visibleDecls {
		visibleCopy[k] = v
	}
	p.mu.Unlock()

	res := ReachResult{
		Generation: gen,
		ScopeID:    b.scopeID,
		ViewID:     b.viewID,
		Revision:   b.revision,
		Coverage: ReachCoverage{
			State:               "partial",
			ManifestEnumerated:  enumerated,
			ExcludedFamilyFiles: excludedFam,
			LanguageFamily:      b.family,
			Role:                p.req.Role,
		},
		Ambiguity: ReachAmbiguity{
			VisibleDeclarations: make(map[string]int),
			MatchCriterion:      "same_name_call_sites",
		},
	}

	if invalidated || subInvalidated {
		res.Coverage.PartialReason = "scope_invalidated"
		return res
	}
	if p.req.Role == ReachRoleCall && !filekind.IsCallableLanguage(p.req.Language) {
		res.Coverage.NonCallableGrammar = true
		res.Coverage.Complete = enumerated
		if res.Coverage.Complete {
			res.Coverage.State = "complete"
		} else {
			res.Coverage.PartialReason = defaultPartialReason(partialWhy, "manifest_incomplete")
		}
		return res
	}

	res.Rows = rowsCopy
	res.DistinctFiles = distinctFiles
	res.DistinctSites = distinctSites
	res.Coverage.AnalyzedFiles = analyzedFiles
	res.Coverage.SkippedFiles = skippedFiles
	res.Ambiguity = computeAmbiguity(visibleCopy, p.normTargets)

	if enumerated {
		totalForSub := countRemainingEligible(b.manifest.Files, b.family, p.req.ExcludeRootID, p.excludePath, p.excludeSubtree)
		remaining := totalForSub - processedEligible
		if remaining < 0 {
			remaining = 0
		}
		if finished && !catchingUp && skipReason != "" && skipReason != "indexing" {
			// Terminal partial build (e.g. quota_cap or canceled).
			res.Coverage.EligibleFiles = totalForSub
			res.Coverage.PendingFiles = remaining
		} else {
			res.Coverage.EligibleFiles = totalForSub
			res.Coverage.PendingFiles = remaining
		}
	} else {
		res.Coverage.EligibleFiles = processedEligible
	}

	complete := finished && !catchingUp && enumerated && res.Coverage.PendingFiles == 0 && res.Coverage.SkippedFiles == 0 && skipReason == ""
	res.Coverage.Complete = complete
	if complete {
		res.Coverage.State = "complete"
		res.Coverage.PartialReason = ""
	} else {
		res.Coverage.State = "partial"
		res.Coverage.PartialReason = defaultPartialReason(skipReason, "indexing")
	}
	return res
}

// WaitGeneration blocks until the shared build advances past afterGen,
// finishes (including this subscriber's catch-up), or ctx is canceled.
func (p *ReachPreparation) WaitGeneration(ctx context.Context, afterGen uint64) (ReachResult, bool) {
	b := p.build
	for {
		b.mu.Lock()
		p.mu.Lock()
		subDone := !p.catchingUp
		subInv := p.catchupInvalidated
		p.mu.Unlock()
		if b.generation > afterGen || (b.finished && subDone) || b.invalidated || subInv {
			b.mu.Unlock()
			return p.Snapshot(), true
		}
		ch := b.changed
		b.mu.Unlock()

		select {
		case <-ctx.Done():
			return p.Snapshot(), false
		case <-ch:
		}
	}
}

// Done closes when both the shared snapshot build and this subscriber's
// asynchronous catch-up finish or are canceled.
func (p *ReachPreparation) Done() <-chan struct{} { return p.done }

// Unsubscribe detaches this selection view from the shared snapshot build,
// cancels any in-flight catch-up, releases its retained bytes immediately, and
// cancels the shared build once no subscribers remain.
func (p *ReachPreparation) Unsubscribe() {
	p.mu.Lock()
	if p.unsubscribed {
		p.mu.Unlock()
		return
	}
	p.unsubscribed = true
	p.catchingUp = false
	cancelCatchup := p.catchupCancel
	releaseSub := p.retainedBytes
	p.retainedBytes = 0
	p.rows = nil
	p.seenRows = nil
	p.seenFiles = nil
	p.visibleDecls = nil
	b := p.build
	p.mu.Unlock()

	if cancelCatchup != nil {
		cancelCatchup()
	}
	if b != nil && b.index != nil && releaseSub > 0 {
		b.index.releaseActiveBytes(releaseSub)
	}
	if b == nil {
		return
	}

	b.mu.Lock()
	delete(b.subscribers, p)
	shouldCancel := len(b.subscribers) == 0 && !b.closed
	var releaseBuild int64
	if shouldCancel {
		b.closed = true
		b.completed = nil
		releaseBuild = b.retainedBytes
		b.retainedBytes = 0
	}
	b.mu.Unlock()

	if shouldCancel {
		if b.index != nil && releaseBuild > 0 {
			b.index.releaseActiveBytes(releaseBuild)
		}
		b.cancel()
		if b.index != nil {
			b.index.mu.Lock()
			if b.index.builds[b.key] == b {
				delete(b.index.builds, b.key)
			}
			b.index.mu.Unlock()
		}
	}
}

func manifestRetainedBytes(m CaptureManifest) int64 {
	size := int64(128 + len(m.ScopeID) + len(m.ViewID) + len(m.IncompleteReason))
	for _, f := range m.Files {
		size += int64(96 + len(f.RootID) + len(f.RootPath) + len(f.Path) + len(f.Language) + len(f.ContentDigest) + len(f.OverlayBytes))
	}
	return size
}

func reachRowBytes(row ReachRow) int64 {
	return int64(128 + len(row.RootID) + len(row.Path) + len(row.Name) + len(row.Language) + len(row.MatchedName))
}

func isExcludedFile(rootID, rel, excludeRootID, excludePath, excludeSubtree string) bool {
	if excludeRootID != "" && rootID != excludeRootID {
		return false
	}
	if excludePath != "" && rel == excludePath {
		return true
	}
	if excludeSubtree != "" && (rel == excludeSubtree || strings.HasPrefix(rel, excludeSubtree+"/")) {
		return true
	}
	return false
}

func snapshotBuildKey(manifest CaptureManifest, family string) string {
	return strings.Join([]string{
		manifest.ScopeID,
		manifest.ViewID,
		strconv.FormatUint(manifest.Revision, 10),
		family,
	}, "\x00")
}

func sortReachRows(rows []ReachRow) {
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.RootID != b.RootID {
			return a.RootID < b.RootID
		}
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		if a.StartByte != b.StartByte {
			return a.StartByte < b.StartByte
		}
		return a.Name < b.Name
	})
}

func computeAmbiguity(visibleDecls map[string]int, normTargets map[string]string) ReachAmbiguity {
	amb := ReachAmbiguity{
		VisibleDeclarations: visibleDecls,
		MatchCriterion:      "same_name_call_sites",
	}
	for normName, count := range visibleDecls {
		if count > 1 {
			amb.AmbiguousNames = append(amb.AmbiguousNames, normTargets[normName])
		}
	}
	sort.Strings(amb.AmbiguousNames)
	if len(amb.AmbiguousNames) > 0 {
		amb.Ambiguous = true
		amb.MatchCriterion = "same_name_call_sites_across_possible_declarations"
	}
	return amb
}
