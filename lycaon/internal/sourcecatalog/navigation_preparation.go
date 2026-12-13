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

type snapshotFileOutcome struct {
	file      PinnedFile
	rel       string
	lang      string
	contentID string
	capture   FileCapture
	skipped   bool
	skipWhy   string
}

// snapshotBuild owns ONE shared incremental capture pass per
// (ScopeID, ViewID, Revision, LanguageFamily). Multiple ReachPreparations with
// different target names or exclusions attach to the same snapshotBuild and
// project their own filtered atomic generations as files complete.
type snapshotBuild struct {
	mu          sync.Mutex
	key         string
	scopeID     string
	viewID      string
	revision    uint64
	family      string
	epoch       uint64
	manifest    CaptureManifest
	index       *CaptureIndex
	subscribers int
	generation  uint64
	outcomes    []snapshotFileOutcome
	excludedFam int
	eligibleTot int
	finished    bool
	invalidated bool
	partialWhy  string
	changed     chan struct{}
	done        chan struct{}
	cancel      context.CancelFunc
	closed      bool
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
	b.outcomes = nil
	b.notifyLocked()
	b.mu.Unlock()
	b.cancel()
}

// ReachPreparation is one selection view (target names, role, exclusions)
// attached to a shared snapshotBuild.
type ReachPreparation struct {
	mu           sync.Mutex
	build        *snapshotBuild
	req          ReachRequest
	unsubscribed bool
}

// StartPreparation attaches a selection view to ONE shared bounded background
// snapshot build keyed by (ScopeID, ViewID, Revision, LanguageFamily).
// Different target names or exclusions on the same cold snapshot share the same
// build and receive progressive atomic generations as files complete.
func (idx *CaptureIndex) StartPreparation(ctx context.Context, req ReachRequest) *ReachPreparation {
	role := req.Role
	if role == "" {
		role = ReachRoleCall
	}
	req.Role = role
	family := filekind.LanguageFamily(req.Language)
	key := snapshotBuildKey(req.Manifest, family)

	idx.mu.Lock()
	epoch := idx.scopeEpochs[req.Manifest.ScopeID]
	build := idx.builds[key]
	if build != nil {
		build.mu.Lock()
		if !build.closed && !build.invalidated && build.epoch == epoch {
			build.subscribers++
			build.mu.Unlock()
			idx.mu.Unlock()
			return &ReachPreparation{build: build, req: req}
		}
		build.mu.Unlock()
	}

	buildCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	manifestCopy := req.Manifest
	manifestCopy.Files = append([]PinnedFile(nil), req.Manifest.Files...)

	build = &snapshotBuild{
		key:         key,
		scopeID:     manifestCopy.ScopeID,
		viewID:      manifestCopy.ViewID,
		revision:    manifestCopy.Revision,
		family:      family,
		epoch:       epoch,
		manifest:    manifestCopy,
		index:       idx,
		subscribers: 1,
		changed:     make(chan struct{}),
		done:        make(chan struct{}),
		cancel:      cancel,
	}
	idx.builds[key] = build
	idx.backgroundBuilds.Add(1)
	idx.mu.Unlock()

	maxFileBytes := req.MaxFileBytes
	if maxFileBytes <= 0 {
		maxFileBytes = defaultCaptureMaxFileBytes
	}
	analyzer := req.Analyzer

	go idx.runSnapshotBuild(buildCtx, build, maxFileBytes, analyzer)
	return &ReachPreparation{build: build, req: req}
}

func (idx *CaptureIndex) runSnapshotBuild(
	ctx context.Context,
	build *snapshotBuild,
	maxFileBytes int64,
	analyzer CaptureAnalyzer,
) {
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
		build.mu.Lock()
		build.finished = true
		if build.partialWhy == "" {
			build.partialWhy = "canceled"
		}
		build.notifyLocked()
		build.mu.Unlock()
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
		outcome, fenced, canceled := idx.analyzeSnapshotItem(ctx, build, item.file, item.rel, item.lang, maxFileBytes, analyzer)
		if fenced || canceled {
			finishBuildCanceled(build, fenced)
			return
		}
		build.mu.Lock()
		if build.invalidated || idx.scopeEpoch(build.scopeID) != build.epoch {
			build.invalidated = true
			build.outcomes = nil
			build.partialWhy = "scope_invalidated"
			build.finished = true
			build.notifyLocked()
			build.mu.Unlock()
			return
		}
		build.outcomes = append(build.outcomes, outcome)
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
		build.outcomes = nil
		build.partialWhy = "scope_invalidated"
	} else if build.partialWhy == "" {
		build.partialWhy = "canceled"
	}
	build.finished = true
	build.notifyLocked()
	build.mu.Unlock()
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
		file:      file,
		rel:       rel,
		lang:      lang,
		contentID: pinnedContentIdentity(file),
	}
	size := file.Size
	if size <= 0 && len(file.OverlayBytes) > 0 {
		size = int64(len(file.OverlayBytes))
	}
	if size > maxFileBytes {
		outcome.skipped = true
		outcome.skipWhy = "size_cap"
		return outcome, false, false
	}
	if analyzer == nil {
		outcome.skipped = true
		outcome.skipWhy = "analyzer_unavailable"
		return outcome, false, false
	}
	reader := file.ReadBytes
	if file.OverlayBytes != nil {
		pinned := append([]byte(nil), file.OverlayBytes...)
		reader = func(context.Context) ([]byte, error) { return pinned, nil }
	}
	if reader == nil {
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
		outcome.skipWhy = "missing_pin"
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

// Snapshot projects the latest atomic generation of the shared snapshotBuild
// through this preparation's target names, role, and exclusions.
func (p *ReachPreparation) Snapshot() ReachResult {
	b := p.build
	req := p.req
	role := req.Role
	if role == "" {
		role = ReachRoleCall
	}

	b.mu.Lock()
	gen := b.generation
	invalidated := b.invalidated
	finished := b.finished
	excludedFam := b.excludedFam
	eligibleTot := b.eligibleTot
	partialWhy := b.partialWhy
	enumerated := b.manifest.Enumerated
	outcomes := append([]snapshotFileOutcome(nil), b.outcomes...)
	b.mu.Unlock()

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
			Role:                role,
		},
		Ambiguity: ReachAmbiguity{
			VisibleDeclarations: make(map[string]int),
			MatchCriterion:      "same_name_call_sites",
		},
	}

	if invalidated {
		res.Coverage.PartialReason = "scope_invalidated"
		return res
	}
	if role == ReachRoleCall && !filekind.IsCallableLanguage(req.Language) {
		res.Coverage.NonCallableGrammar = true
		res.Coverage.Complete = enumerated
		if res.Coverage.Complete {
			res.Coverage.State = "complete"
		} else {
			res.Coverage.PartialReason = defaultPartialReason(partialWhy, "manifest_incomplete")
		}
		return res
	}

	normTargets := normalizeTargetNames(req.Language, req.TargetNames)
	excludePath := filepath.ToSlash(strings.TrimSpace(req.ExcludePath))
	excludeSubtree := strings.TrimSuffix(filepath.ToSlash(strings.TrimSpace(req.ExcludeSubtree)), "/")

	type rowDedupKey struct {
		rootID    string
		path      string
		contentID string
		startByte int
		endByte   int
		name      string
	}
	seenRows := make(map[rowDedupKey]struct{})
	seenFiles := make(map[string]struct{})
	visibleDecls := make(map[string]int, len(normTargets))
	skipReason := partialWhy
	processedEligible := 0

	for _, o := range outcomes {
		if isExcludedFile(o.file.RootID, o.rel, req.ExcludeRootID, excludePath, excludeSubtree) {
			continue
		}
		processedEligible++
		if o.skipped {
			res.Coverage.SkippedFiles++
			if skipReason == "" {
				skipReason = o.skipWhy
			}
			continue
		}
		res.Coverage.AnalyzedFiles++

		effectiveLang := o.capture.Language
		if effectiveLang == "" {
			effectiveLang = o.lang
		}
		for _, def := range o.capture.Definitions {
			normDef := filekind.NormalizeIdentifier(effectiveLang, def.Name)
			if _, wanted := normTargets[normDef]; wanted {
				visibleDecls[normDef]++
			}
		}
		switch role {
		case ReachRoleCall:
			for _, call := range o.capture.Calls {
				normCall := filekind.NormalizeIdentifier(effectiveLang, call.Name)
				matched, wanted := normTargets[normCall]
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
				if _, dup := seenRows[dk]; dup {
					continue
				}
				seenRows[dk] = struct{}{}
				seenFiles[o.file.RootID+"\x00"+o.rel] = struct{}{}
				res.Rows = append(res.Rows, ReachRow{
					RootID:      o.file.RootID,
					Path:        o.rel,
					Line:        call.Line,
					StartByte:   call.StartByte,
					EndByte:     call.EndByte,
					Name:        call.Name,
					Language:    effectiveLang,
					MatchedName: matched,
				})
			}
		case ReachRoleDefinition:
			for _, def := range o.capture.Definitions {
				normDef := filekind.NormalizeIdentifier(effectiveLang, def.Name)
				matched, wanted := normTargets[normDef]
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
				if _, dup := seenRows[dk]; dup {
					continue
				}
				seenRows[dk] = struct{}{}
				seenFiles[o.file.RootID+"\x00"+o.rel] = struct{}{}
				line := def.NameLine
				if line <= 0 {
					line = def.FirstLine
				}
				res.Rows = append(res.Rows, ReachRow{
					RootID:      o.file.RootID,
					Path:        o.rel,
					Line:        line,
					StartByte:   def.StartByte,
					EndByte:     def.EndByte,
					Name:        def.Name,
					Language:    effectiveLang,
					MatchedName: matched,
				})
			}
		}
	}

	sortReachRows(res.Rows)
	res.DistinctFiles = len(seenFiles)
	res.DistinctSites = len(res.Rows)
	res.Ambiguity = computeAmbiguity(visibleDecls, normTargets)

	if enumerated {
		remaining := 0
		if !finished && len(outcomes) < eligibleTot {
			remaining = countRemainingEligible(b.manifest.Files, b.family, req.ExcludeRootID, excludePath, excludeSubtree) - processedEligible
			if remaining < 0 {
				remaining = 0
			}
		}
		res.Coverage.EligibleFiles = processedEligible + remaining
		res.Coverage.PendingFiles = remaining
	} else {
		res.Coverage.EligibleFiles = processedEligible
	}

	complete := finished && enumerated && res.Coverage.PendingFiles == 0 && res.Coverage.SkippedFiles == 0 && skipReason == ""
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
// finishes, or ctx is canceled.
func (p *ReachPreparation) WaitGeneration(ctx context.Context, afterGen uint64) (ReachResult, bool) {
	b := p.build
	for {
		b.mu.Lock()
		if b.generation > afterGen || b.finished || b.invalidated {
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

// Done closes when the shared snapshot build finishes or is canceled.
func (p *ReachPreparation) Done() <-chan struct{} { return p.build.done }

// Unsubscribe detaches this selection view from the shared snapshot build and
// cancels the build once no subscribers remain.
func (p *ReachPreparation) Unsubscribe() {
	p.mu.Lock()
	if p.unsubscribed {
		p.mu.Unlock()
		return
	}
	p.unsubscribed = true
	b := p.build
	p.mu.Unlock()

	b.mu.Lock()
	if b.subscribers > 0 {
		b.subscribers--
	}
	shouldCancel := b.subscribers == 0 && !b.closed
	if shouldCancel {
		b.closed = true
	}
	b.mu.Unlock()

	if shouldCancel {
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
