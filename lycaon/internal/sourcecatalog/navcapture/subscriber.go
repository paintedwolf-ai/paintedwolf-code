package navcapture

import (
	"context"
	"maps"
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
	if p.unsubscribed {
		return
	}
	if p.exclude.covers(o.file.RootID, o.rel) {
		return
	}
	if o.skip != "" || p.quotaExceeded {
		p.skippedFiles++
		p.skipReason = p.skipReason.or(o.skip)
		return
	}
	lang, ok := o.capture.languageIn(o.lang, p.build.family)
	if !ok {
		p.analyzedFiles++
		return
	}
	// A file is counted with all of its rows or, when they do not fit, with
	// none of them.
	found := p.match(o.file.RootID, o.rel, o.contentID, lang, o.capture)
	if !p.retained.grow(found.bytes()) {
		p.quotaExceeded = true
		p.skippedFiles++
		p.skipReason = p.skipReason.or(ReasonQuotaCap)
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
	res := newReachResult(b.manifest, b.family)
	b.mu.Lock()
	res.Generation = b.generation
	finished := b.finished
	reason := b.manifest.incompleteReason().or(b.partialWhy)
	b.mu.Unlock()
	if !filekind.IsCallableLanguage(p.req.Language) {
		res.Finished = finished
		res.Coverage.NonCallableGrammar = true
		res.Coverage.settle(0, true, reason)
		return res
	}
	eligible := 0
	if b.manifest.Enumerated {
		eligible = p.eligible()
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.rowsDirty {
		sortReachRows(p.rows)
		p.rowsDirty = false
	}
	res.Finished = finished && !p.catchingUp
	res.Rows = append([]ReachRow(nil), p.rows...)
	res.DistinctFiles = len(p.seenFiles)
	res.DistinctSites = len(p.rows)
	res.Coverage.AnalyzedFiles = p.analyzedFiles
	res.Coverage.SkippedFiles = p.skippedFiles
	res.Coverage.settle(eligible, res.Finished, reason.or(p.skipReason).or(p.reason()))
	res.Ambiguity = computeAmbiguity(maps.Clone(p.visibleDecls), p.normTargets)
	return res
}

// WaitGeneration blocks until the shared build advances past afterGen,
// finishes (including this subscriber's catch-up), or ctx is canceled.
func (p *ReachPreparation) WaitGeneration(ctx context.Context, afterGen uint64) (ReachResult, bool) {
	b := p.build
	for {
		b.mu.Lock()
		generation, finished, ch := b.generation, b.finished, b.changed
		b.mu.Unlock()
		p.mu.Lock()
		subDone := !p.catchingUp
		p.mu.Unlock()
		if generation > afterGen || (finished && subDone) {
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
		size += int64(96 + len(f.RootID) + len(f.RootPath) + len(f.Path))
	}
	return size
}

func reachRowBytes(row ReachRow) int64 {
	return int64(128 + len(row.RootID) + len(row.Path) + len(row.Name) + len(row.Language) + len(row.MatchedName))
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

const (
	criterionSameName       = "same_name_call_sites"
	criterionSeveralTargets = "same_name_call_sites_across_possible_declarations"
)

func computeAmbiguity(visibleDecls map[string]int, normTargets map[string]string) ReachAmbiguity {
	amb := ReachAmbiguity{VisibleDeclarations: visibleDecls, MatchCriterion: criterionSameName}
	for normName, count := range visibleDecls {
		if count > 1 {
			amb.AmbiguousNames = append(amb.AmbiguousNames, normTargets[normName])
		}
	}
	sort.Strings(amb.AmbiguousNames)
	if len(amb.AmbiguousNames) > 0 {
		amb.Ambiguous = true
		amb.MatchCriterion = criterionSeveralTargets
	}
	return amb
}
