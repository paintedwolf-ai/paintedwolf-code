package symbolsearch

import (
	"context"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/projectsource"
)

const retainedDeclarationBytes = 1 << 20

// Progress is disposable, caller-serialized state. Its caller binds it to one
// query and scope; retained matches are confirmed against their files.
// Only one candidate batch and the best bounded result set survive a request.
type Progress struct {
	phase         int
	pending       []projectsource.DeclarationSearchHit
	discoveryDone bool
	pageFull      bool // better matches filled the last page
	matches       []Match
	versions      map[projectsource.DeclarationFileKey]projectsource.DeclarationVersion
	trimmed       bool // more matches were found than are retained
	gaps          []projectsource.DeclarationGap
	discoveryGaps []projectsource.DeclarationGap
}

// Complete reports whether the same request has nothing left to resume.
func (p *Progress) Complete() bool {
	return p != nil && len(p.pending) == 0 && (p.phase >= 2 || p.pageFull)
}

func (r *symbolSearchRun) advance(ctx context.Context, query string, limit int, wall, abbreviationWall, outlineWall time.Duration, state *Progress, resume bool) error {
	discoveryEnd := time.Now().Add(wall)
	outlineLeft := outlineWall
	state.pageFull = false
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
				// Better matches fill the page; a larger limit resumes here.
				state.pageFull = true
				break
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
				return err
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
	r.confirmMatches(ctx, state)
	r.saveProgress(state)
	for _, gap := range state.gaps {
		r.coverage.Gaps = mergeDeclarationGap(r.coverage.Gaps, gap)
	}
	r.coverage.Gaps = append(r.coverage.Gaps, state.discoveryGaps...)
	if ctx.Err() != nil {
		r.coverage.Gaps = mergeDeclarationGap(r.coverage.Gaps, projectsource.DeclarationGap{Reason: projectsource.DeclarationTimeBudget})
	}
	if state.phase < 2 && !state.pageFull {
		reason := projectsource.DeclarationPending
		if !resume {
			reason = projectsource.DeclarationSymbolBudget
		}
		r.coverage.Gaps = mergeDeclarationGap(r.coverage.Gaps, projectsource.DeclarationGap{Reason: reason})
	}
	r.incomplete = r.coverage.Incomplete()
	return nil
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
		source, err := projectsource.ReadDeclarationSource(r.p, file.RootID, file.Path)
		var symbols []projectsource.SourceSymbol
		if err == nil {
			symbols, err = source.Declarations(ctx)
		}
		if ctx.Err() != nil {
			break
		}
		key := projectsource.DeclarationFileKey{RootID: file.RootID, Path: file.Path}
		consumed[key] = true
		r.filesLeft--
		// A later pass may read a file again; its matches come from the last read.
		r.matches = slices.DeleteFunc(r.matches, func(m Match) bool { return m.file() == key })
		if n := len(r.passes); n > 0 {
			r.passes[n-1].Files++
		}
		if err != nil {
			state.skipUnread(err)
			continue
		}
		picked := r.pick(file, symbols, source.Content)
		if len(picked) > 0 {
			r.versions[key] = source.Version
			r.readNow[key] = true
			r.matches = append(r.matches, picked...)
			// Keep only the strongest results plus one probe, independent of tree size.
			r.trimMatches()
		}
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
			r.trimmed = true
			break
		}
	}
	r.matches = unique
}

func (r *symbolSearchRun) saveProgress(state *Progress) {
	r.trimMatches()
	state.matches = append([]Match(nil), r.matches...)
	state.trimmed = r.trimmed
	state.versions = make(map[projectsource.DeclarationFileKey]projectsource.DeclarationVersion, len(state.matches))
	for _, m := range state.matches {
		state.versions[m.file()] = r.versions[m.file()]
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
			gaps[i].Count = max(gaps[i].Count, gap.Count)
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
