package navcapture

import (
	"context"
	"sort"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/filekind"
)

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
	if o.lang == "" && o.capture.Language != "" && p.build != nil && !filekind.LanguageMatchesFamily(o.capture.Language, p.build.family) {
		p.analyzedFiles++
		return
	}
	// A file is counted with all of its rows or, when they do not fit, with
	// none of them.
	found := p.match(o.file.RootID, o.rel, o.contentID, effectiveLang, o.capture)
	if !p.retained.grow(found.bytes()) {
		p.quotaExceeded = true
		p.skippedFiles++
		if p.skipReason == "" {
			p.skipReason = "quota_cap"
		}
		return
	}
	p.accept(found)
	p.analyzedFiles++
	p.rowsDirty = p.rowsDirty || len(found.rows) > 0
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
		Generation:      gen,
		ScopeGeneration: b.invalidationGen, Finished: finished && !catchingUp,
		ScopeID:  b.scopeID,
		ViewID:   b.viewID,
		Revision: b.revision,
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
	res.Ambiguity = computeAmbiguity(p.req.Role, visibleCopy, p.normTargets)

	if enumerated {
		totalForSub := p.eligible()
		remaining := totalForSub - processedEligible
		if remaining < 0 {
			remaining = 0
		}
		res.Coverage.EligibleFiles = totalForSub
		res.Coverage.PendingFiles = remaining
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
		generation, finished, invalidated, ch := b.generation, b.finished, b.invalidated, b.changed
		b.mu.Unlock()
		p.mu.Lock()
		subDone := !p.catchingUp
		subInv := p.catchupInvalidated
		p.mu.Unlock()
		if generation > afterGen || (finished && subDone) || invalidated || subInv {
			return p.Snapshot(), true
		}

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
	p.dropRowsLocked()
	b := p.build
	p.mu.Unlock()

	if cancelCatchup != nil {
		cancelCatchup()
	}
	b.mu.Lock()
	delete(b.subscribers, p)
	shouldCancel := len(b.subscribers) == 0 && !b.closed
	if shouldCancel {
		b.closed = true
		b.completed = nil
	}
	b.mu.Unlock()

	if shouldCancel {
		b.retained.release()
		b.cancel()
		b.index.mu.Lock()
		if b.index.builds[b.key] == b {
			delete(b.index.builds, b.key)
		}
		b.index.mu.Unlock()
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
		manifest.RootID,
		manifest.ViewID,
		strconv.FormatUint(manifest.Revision, 10),
		manifest.PathRules,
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

func computeAmbiguity(role ReachRole, visibleDecls map[string]int, normTargets map[string]string) ReachAmbiguity {
	criterion := "same_name_call_sites"
	ambiguousCriterion := "same_name_call_sites_across_possible_declarations"
	if role == ReachRoleDefinition {
		criterion = "same_name_definitions"
		ambiguousCriterion = "same_name_definitions_across_possible_declarations"
	}
	amb := ReachAmbiguity{
		VisibleDeclarations: visibleDecls,
		MatchCriterion:      criterion,
	}
	for normName, count := range visibleDecls {
		if count > 1 {
			amb.AmbiguousNames = append(amb.AmbiguousNames, normTargets[normName])
		}
	}
	sort.Strings(amb.AmbiguousNames)
	if len(amb.AmbiguousNames) > 0 {
		amb.Ambiguous = true
		amb.MatchCriterion = ambiguousCriterion
	}
	return amb
}
