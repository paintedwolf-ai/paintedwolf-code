package symbolsearch

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/projectsource"
)

const retainedDeclarationBytes = 1 << 20

// Progress is disposable, caller-serialized state. Its caller binds
// it to query, scope, catalog revisions, and content epochs before every use.
// Only one candidate batch and the best bounded result set survive a request.
type Progress struct {
	phase         int
	pending       []projectsource.DeclarationSearchHit
	discoveryDone bool
	live          bool // the inventory ran out of time for this query
	matches       []Match
	fileDigests   map[projectsource.DeclarationFileKey]string
	gaps          []projectsource.DeclarationGap
	discoveryGaps []projectsource.DeclarationGap
	// skipped says what is wrong with the files whose declarations are not all
	// known. Both passes can meet one.
	skipped map[projectsource.DeclarationFileKey]string
}

// Complete reports whether every pass has finished.
func (p *Progress) Complete() bool { return p != nil && p.phase >= 2 }

// RetainedFileDigests returns the raw content SHA-256 digests observed at the
// exact source reads that produced the currently retained matches.
func (p *Progress) RetainedFileDigests() map[projectsource.DeclarationFileKey]string {
	if p == nil || len(p.fileDigests) == 0 {
		return nil
	}
	out := make(map[projectsource.DeclarationFileKey]string, len(p.fileDigests))
	for k, v := range p.fileDigests {
		out[k] = v
	}
	return out
}

// DropDeferredFiles discards retained matches for files whose revalidation was
// deferred due to the validation byte/time budget WITHOUT prepending them to
// pending, so forward continuation through later candidates is never starved.
// It records the budget gap in the kept progress in the same step so later
// resumed requests cannot report the shortened list as complete.
func (p *Progress) DropDeferredFiles(deferred map[projectsource.DeclarationFileKey]bool, byteLimit int) {
	if p == nil || len(deferred) == 0 {
		return
	}
	kept := p.matches[:0]
	for _, m := range p.matches {
		if deferred[projectsource.DeclarationFileKey{RootID: m.RootID, Path: m.Path}] {
			continue
		}
		kept = append(kept, m)
	}
	clear(p.matches[len(kept):])
	p.matches = kept
	for key := range deferred {
		delete(p.fileDigests, key)
	}
	count := len(deferred)
	limit := byteLimit
	for _, gap := range p.gaps {
		if gap.Reason == projectsource.DeclarationSymbolBudget {
			count += gap.Count
			if limit == 0 {
				limit = gap.Limit
			}
		}
	}
	p.gaps = mergeDeclarationGap(p.gaps, projectsource.DeclarationGap{
		Reason: projectsource.DeclarationSymbolBudget,
		Count:  count,
		Limit:  limit,
	})
}

// DropAndRequeueFiles surgically discards retained matches for files whose
// content changed and re-queues those paths into pending so the next slice
// re-outlines them without discarding clean progress from earlier slices.
func (p *Progress) DropAndRequeueFiles(stale map[projectsource.DeclarationFileKey]bool) {
	if p == nil || len(stale) == 0 {
		return
	}
	kept := p.matches[:0]
	for _, m := range p.matches {
		if stale[projectsource.DeclarationFileKey{RootID: m.RootID, Path: m.Path}] {
			continue
		}
		kept = append(kept, m)
	}
	clear(p.matches[len(kept):])
	p.matches = kept
	for key := range stale {
		delete(p.fileDigests, key)
	}
	alreadyPending := make(map[projectsource.DeclarationFileKey]bool, len(p.pending))
	for _, hit := range p.pending {
		alreadyPending[projectsource.DeclarationFileKey{
			RootID: hit.RootID,
			Path:   strings.ReplaceAll(strings.TrimSpace(hit.Path), "\\", "/"),
		}] = true
	}
	requeued := make([]projectsource.DeclarationSearchHit, 0, len(stale))
	for key := range stale {
		if alreadyPending[key] {
			continue
		}
		requeued = append(requeued, projectsource.DeclarationSearchHit{
			RootID: key.RootID,
			Path:   key.Path,
		})
	}
	if len(requeued) > 0 {
		sort.Slice(requeued, func(i, j int) bool {
			if requeued[i].RootID != requeued[j].RootID {
				return requeued[i].RootID < requeued[j].RootID
			}
			return requeued[i].Path < requeued[j].Path
		})
		p.pending = append(requeued, p.pending...)
		if p.phase >= 2 {
			p.phase = 0
		}
	}
}

func (r *symbolSearchRun) advance(ctx context.Context, query string, limit int, wall, abbreviationWall, outlineWall time.Duration, state *Progress, resume bool) (bool, error) {
	discoveryEnd := time.Now().Add(wall)
	outlineLeft := outlineWall
	for state.phase < 2 {
		match, pattern := projectsource.DeclarationMatchSubstring, query
		if r.exact {
			match = projectsource.DeclarationMatchWholeWord
		}
		if state.phase == 1 {
			hump, ok := symbolHumpPattern(query)
			if r.exact || !ok || r.countBetterThan(symbolTierPrefix) > 0 {
				state.phase = 2
				break
			}
			if r.countBetterThan(symbolTierHump) >= limit {
				r.saveProgress(state)
				for _, gap := range state.gaps {
					r.coverage.Gaps = mergeDeclarationGap(r.coverage.Gaps, gap)
				}
				r.coverage.Gaps = append(r.coverage.Gaps, state.discoveryGaps...)
				return true, nil
			}
			match, pattern = projectsource.DeclarationMatchRegexp, hump
			discoveryEnd = time.Now().Add(abbreviationWall)
		}
		if len(state.pending) == 0 && !state.discoveryDone {
			remaining := time.Until(discoveryEnd)
			if remaining <= 0 || ctx.Err() != nil || r.filesLeft <= 0 {
				break
			}
			started := time.Now()
			hits, coverage, err := r.search(ctx, projectsource.DeclarationSearchQuery{
				ProjectID: r.p.SourceID(), Roots: r.discoveryRoots(), Pattern: pattern, Match: match,
				ExcludeDirs: append([]string(nil), r.excludes...), HitCap: DiscoveryFileCap,
				Wall: remaining, Continue: true,
			})
			if err != nil {
				if ctx.Err() != nil {
					break
				}
				return false, err
			}
			r.passes = append(r.passes, Pass{Match: match, Hits: len(hits), Partial: coverage.Incomplete(), Discovery: time.Since(started)})
			state.pending = hits
			state.discoveryDone = !coverage.Limited
			state.discoveryGaps = nil
			for _, gap := range coverage.Gaps {
				if gap.Reason.Retryable() {
					state.discoveryDone = false
					state.discoveryGaps = append(state.discoveryGaps, gap)
				} else {
					state.gaps = mergeDeclarationGap(state.gaps, gap)
				}
			}
			if coverage.Limited && !resume {
				state.gaps = mergeDeclarationGap(state.gaps, projectsource.DeclarationGap{Reason: projectsource.DeclarationSymbolBudget, Limit: DiscoveryFileCap})
				state.discoveryDone = true
			}
		}
		started := time.Now()
		outlineCtx, cancel := context.WithTimeout(ctx, max(outlineLeft, time.Nanosecond))
		r.outlinePending(outlineCtx, state)
		cancel()
		outlineLeft -= time.Since(started)
		if n := len(r.passes); n > 0 {
			r.passes[n-1].Outline += time.Since(started)
		}
		if len(state.pending) > 0 || !state.discoveryDone {
			break
		}
		state.phase++
		state.discoveryDone = false
	}
	r.saveProgress(state)
	for _, gap := range state.gaps {
		r.coverage.Gaps = mergeDeclarationGap(r.coverage.Gaps, gap)
	}
	r.coverage.Gaps = append(r.coverage.Gaps, state.discoveryGaps...)
	if ctx.Err() != nil {
		r.coverage.Gaps = mergeDeclarationGap(r.coverage.Gaps, projectsource.DeclarationGap{Reason: projectsource.DeclarationTimeBudget})
	}
	if state.phase < 2 {
		r.coverage.Gaps = mergeDeclarationGap(r.coverage.Gaps, unfinishedGap(resume))
	}
	return false, nil
}

// unfinishedGap is the gap left when time ran out: pending when another request
// can resume the search, otherwise a spent budget.
func unfinishedGap(resume bool) projectsource.DeclarationGap {
	if resume {
		return projectsource.DeclarationGap{Reason: projectsource.DeclarationPending}
	}
	return projectsource.DeclarationGap{Reason: projectsource.DeclarationSymbolBudget}
}

func (r *symbolSearchRun) discoveryRoots() []projectsource.DeclarationSearchRoot {
	roots := make([]projectsource.DeclarationSearchRoot, 0, len(r.roots))
	for _, root := range r.roots {
		roots = append(roots, root.DeclarationSearchRoot)
	}
	return roots
}

func (r *symbolSearchRun) outlinePending(ctx context.Context, state *Progress) {
	files := r.rankCandidates(projectsource.DeclarationFilesFromHits(state.pending))
	consumed := map[projectsource.DeclarationFileKey]bool{}
	for _, file := range files {
		if r.filesLeft <= 0 || ctx.Err() != nil {
			break
		}
		found := projectsource.ReadSourceDeclarations(ctx, r.p, file.RootID, file.Path)
		if ctx.Err() != nil {
			break
		}
		key := projectsource.DeclarationFileKey{RootID: file.RootID, Path: file.Path}
		consumed[key] = true
		r.filesLeft--
		if n := len(r.passes); n > 0 {
			r.passes[n-1].Files++
		}
		if found.Problem != "" {
			if state.skipped == nil {
				state.skipped = map[projectsource.DeclarationFileKey]string{}
			}
			state.skipped[key] = found.Problem
		}
		picked := r.pick(file, found.Symbols, found.Content)
		if len(picked) > 0 {
			r.fileDigests[key] = found.SHA256
			r.matches = append(r.matches, picked...)
			// Keep only the strongest results plus one probe, independent of tree size.
			r.trimMatches()
		}
	}
	if len(state.skipped) > 0 {
		state.gaps = mergeDeclarationGap(state.gaps, projectsource.SkippedFilesGap(state.skipped))
	}
	pending := state.pending[:0]
	for _, hit := range state.pending {
		if !consumed[projectsource.DeclarationFileKey{RootID: hit.RootID, Path: strings.ReplaceAll(strings.TrimSpace(hit.Path), "\\", "/")}] {
			pending = append(pending, hit)
		}
	}
	clear(state.pending[len(pending):])
	state.pending = pending
}

func (r *symbolSearchRun) trimMatches() {
	sort.SliceStable(r.matches, func(i, j int) bool { return symbolMatchLess(r.matches[i], r.matches[j]) })
	unique := make([]Match, 0, min(len(r.matches), MaxLimit+1))
	bytesLeft := retainedDeclarationBytes
	for _, match := range r.matches {
		if len(unique) > 0 {
			prev := unique[len(unique)-1]
			if prev.RootID == match.RootID && prev.Path == match.Path && prev.Line == match.Line && prev.Name == match.Name && prev.Kind == match.Kind {
				continue
			}
		}
		size := len(match.Name) + len(match.Path) + len(match.Signature) + len(match.Highlights)*16 + 128
		if size > bytesLeft {
			r.coverage.Gaps = mergeDeclarationGap(r.coverage.Gaps, projectsource.DeclarationGap{Reason: projectsource.DeclarationSymbolBudget, Limit: retainedDeclarationBytes})
			continue
		}
		bytesLeft -= size
		match.Name = strings.Clone(match.Name)
		match.Signature = strings.Clone(match.Signature)
		unique = append(unique, match)
		if len(unique) == MaxLimit+1 {
			break
		}
	}
	r.matches = unique
}

func (r *symbolSearchRun) saveProgress(state *Progress) {
	r.trimMatches()
	state.matches = append([]Match(nil), r.matches...)
	if len(state.matches) == 0 {
		state.fileDigests = nil
	} else {
		digests := make(map[projectsource.DeclarationFileKey]string, len(state.matches))
		for _, m := range state.matches {
			key := projectsource.DeclarationFileKey{RootID: m.RootID, Path: m.Path}
			digests[key] = r.fileDigests[key]
		}
		state.fileDigests = digests
	}
	for _, gap := range r.coverage.Gaps {
		if !gap.Reason.Retryable() {
			state.gaps = mergeDeclarationGap(state.gaps, gap)
		}
	}
}

func mergeDeclarationGap(gaps []projectsource.DeclarationGap, gap projectsource.DeclarationGap) []projectsource.DeclarationGap {
	for i := range gaps {
		if gaps[i].Reason == gap.Reason {
			if gap.Count > gaps[i].Count {
				gaps[i].Count, gaps[i].Message = gap.Count, gap.Message
			}
			if gaps[i].Limit == 0 && gap.Limit > 0 {
				gaps[i].Limit = gap.Limit
			}
			return gaps
		}
	}
	return append(gaps, gap)
}

// Rank within a bounded batch before spending the outline allocation.
func (r *symbolSearchRun) rankCandidates(files []projectsource.DeclarationFile) []projectsource.DeclarationFile {
	type candidate struct {
		file  projectsource.DeclarationFile
		tier  symbolMatchTier
		depth int
	}
	ranked := make([]candidate, 0, len(files))
	for _, file := range files {
		tier := symbolTierNone
		for _, snippet := range file.Snippets {
			tier = min(tier, r.matcher.bestTokenTier(snippet))
		}
		ranked = append(ranked, candidate{file, tier, strings.Count(file.Path, "/")})
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].tier != ranked[j].tier {
			return ranked[i].tier < ranked[j].tier
		}
		return ranked[i].depth < ranked[j].depth
	})
	for i, candidate := range ranked {
		files[i] = candidate.file
	}
	return files
}
