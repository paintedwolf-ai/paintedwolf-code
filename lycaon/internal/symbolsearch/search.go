package symbolsearch

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/runeclamp"
)

// Project symbol search bounds. The limit sets Limited; the other bounds set
// Incomplete when they stop discovery.
const (
	MinQueryRunes = 2
	DefaultLimit  = 50
	MaxLimit      = 200
	// DiscoveryFileCap bounds nominated files per discovery batch.
	DiscoveryFileCap = 1000
	// OutlineFileCap bounds files outlined per request.
	OutlineFileCap = 48
	// DiscoveryWall is the default literal discovery allocation.
	DiscoveryWall = 750 * time.Millisecond
	// AbbreviationWall bounds the abbreviation pass, which scans content
	// without a literal to narrow it.
	AbbreviationWall = 250 * time.Millisecond
)

// IndexedDeclaration is one verified declaration candidate supplied by the
// persistent declaration inventory.
type IndexedDeclaration struct {
	RootID      string
	Path        string
	Line        int
	Name        string
	Kind        projectsource.SourceSymbolKind
	RevisionKey string
}

// IndexedDeclarations is an answer from the persistent declaration inventory.
type IndexedDeclarations struct {
	Rows []IndexedDeclaration
	// Coverage names what the inventory could not read. Rows leaves out only
	// that, and live discovery could not read it either.
	Coverage projectsource.DeclarationCoverage
}

// IndexedDeclarationLookup queries verified persisted declarations for the
// requested roots. Returning scanned=false tells Run to fall back to live
// content discovery, because files are left that no scan has settled.
type IndexedDeclarationLookup func(ctx context.Context, roots []projectsource.DeclarationSearchRoot, query string, exact, caseSensitive bool) (found IndexedDeclarations, scanned bool, err error)

// Request names declarations to find in a project's roots.
type Request struct {
	Query string
	// RootIDs narrows the search to these roots; empty searches every root.
	RootIDs []string
	Limit   int
	// CaseSensitive keeps names whose matched characters spell Query exactly.
	CaseSensitive bool
	// Exact keeps whole-name matches only.
	Exact bool
	// ExcludeDirs carries catalog-provided dependency and build directories.
	ExcludeDirs []string
	// Admits applies the caller's query filters before retaining or capping results.
	Admits func(rootID, path, name string) bool
	// Wall bounds literal discovery; zero uses DiscoveryWall.
	Wall time.Duration
	// AbbreviationWall bounds the abbreviation pass; zero uses AbbreviationWall.
	AbbreviationWall time.Duration
	OutlineWall      time.Duration
	// Progress retains bounded work between requests with the same source identity.
	Progress *Progress
	// IndexedDeclarations optionally supplies verified declarations from the
	// persistent declaration inventory. When nil or incomplete, Run falls back
	// to the live content-discovery + outline pipeline.
	IndexedDeclarations IndexedDeclarationLookup
	// VerifyIndexedRevision optionally verifies that a cached declaration's
	// RevisionKey still matches the live file on disk before hydrating it.
	VerifyIndexedRevision func(rootPath, relPath, revisionKey string) bool
}

// Match is one declaration whose name matches the query.
type Match struct {
	RootID string
	Path   string
	Line   int
	Name   string
	Kind   projectsource.SourceSymbolKind
	// Highlights are code point ranges of Name the query matched.
	Highlights []projectsource.SourceTextRange
	// Signature is the declaration's source line, trimmed.
	Signature string
	tier      symbolMatchTier
	rootOrder int
}

// MatchRank orders how the name answers the query, 0 strongest: the query's
// own spelling, the whole name, a prefix, a word start, an abbreviation, then
// a substring.
func (m Match) MatchRank() int { return int(m.tier) }

// Result is the ranked match list for one query.
type Result struct {
	Symbols []Match
	// Limited means the limit cut matches that were found.
	Limited  bool
	Coverage projectsource.DeclarationCoverage
	// Passes say where discovery and outlining spent the request's time.
	Passes []Pass
	// FilesOutlined counts candidate files whose outlines were read during this
	// request, including resumed pending slices that ran no new discovery pass.
	FilesOutlined int
}

// Incomplete reports whether any coverage gap left this answer partial.
func (r Result) Incomplete() bool {
	return r.Coverage.Incomplete()
}

// Pass reports one discovery pass and the outlining that followed it.
type Pass struct {
	Match     projectsource.DeclarationMatch
	Hits      int
	Files     int
	Partial   bool
	Discovery time.Duration
	Outline   time.Duration
}

// Run finds declarations by name across project roots.
// Content discovery nominates files, their outlines confirm declarations, and
// names rank exact, prefix, word start, abbreviation, then substring. Headings
// are prose, not declarations, and never match.
func Run(
	ctx context.Context,
	p projectsource.ProjectSource,
	req Request,
	search projectsource.DeclarationSearch,
) (Result, error) {
	query := strings.TrimSpace(req.Query)
	if utf8.RuneCountInString(query) < MinQueryRunes {
		return Result{Symbols: []Match{}}, nil
	}
	if p == nil || len(p.SourceRoots()) == 0 {
		return Result{}, projectsource.ErrSourceNoRoot
	}
	if search == nil {
		return Result{}, errors.New("declaration search is required")
	}
	roots, err := symbolSearchRoots(p, req.RootIDs)
	if err != nil {
		return Result{}, err
	}
	limit := req.Limit
	if limit <= 0 {
		limit = DefaultLimit
	}
	limit = min(limit, MaxLimit)
	wall, abbreviationWall := req.Wall, req.AbbreviationWall
	if wall <= 0 {
		wall = DiscoveryWall
	}
	if abbreviationWall <= 0 {
		abbreviationWall = AbbreviationWall
	}

	progress := req.Progress
	if progress == nil {
		progress = &Progress{}
	}
	fileDigests := make(map[projectsource.DeclarationFileKey]string, len(progress.fileDigests))
	for k, v := range progress.fileDigests {
		fileDigests[k] = v
	}
	run := &symbolSearchRun{
		p: p, search: search, matcher: newSymbolNameMatcher(query),
		caseSensitive: req.CaseSensitive, exact: req.Exact, roots: roots,
		admits:   req.Admits,
		excludes: req.ExcludeDirs, filesLeft: OutlineFileCap,
		matches:     append([]Match(nil), progress.matches...),
		fileDigests: fileDigests,
	}
	outlineWall := req.OutlineWall
	if outlineWall <= 0 {
		outlineWall = wall
	}
	if req.IndexedDeclarations != nil && progress.phase == 0 && len(progress.pending) == 0 && !progress.discoveryDone {
		idxStart := time.Now()
		res, used, idxErr := run.tryIndexedDeclarations(ctx, query, limit, wall, outlineWall, req.IndexedDeclarations, req.VerifyIndexedRevision)
		if idxErr != nil {
			return Result{}, idxErr
		}
		if used {
			return res, nil
		}
		// Account for elapsed time on fallback so the live pass never restarts
		// a full wall budget after an expensive indexed miss.
		elapsed := time.Since(idxStart)
		wall = max(time.Nanosecond, wall-elapsed)
		outlineWall = max(time.Nanosecond, outlineWall-elapsed)
	}
	fullPage, err := run.advance(ctx, query, limit, wall, abbreviationWall, outlineWall, progress, req.Progress != nil)
	if err != nil {
		run.saveProgress(progress)
		return Result{}, err
	}

	matches := run.matches
	sort.SliceStable(matches, func(i, j int) bool { return symbolMatchLess(matches[i], matches[j]) })
	limited := fullPage || len(matches) > limit
	if len(matches) > limit {
		matches = matches[:limit]
	}
	if matches == nil {
		matches = []Match{}
	}
	return Result{Symbols: matches, Limited: limited, Passes: run.passes, FilesOutlined: run.filesOutlined, Coverage: run.coverage}, nil
}

type symbolSearchRoot struct {
	projectsource.DeclarationSearchRoot
	order int
}

// symbolSearchRoots selects every root, or the roots rootIDs names, in the
// project's root order.
func symbolSearchRoots(p projectsource.ProjectSource, rootIDs []string) ([]symbolSearchRoot, error) {
	wanted := map[string]bool{}
	for _, id := range rootIDs {
		if id = strings.TrimSpace(id); id != "" {
			wanted[id] = true
		}
	}
	out := make([]symbolSearchRoot, 0, len(p.SourceRoots()))
	for i, root := range p.SourceRoots() {
		if len(wanted) > 0 && !wanted[root.ID] {
			continue
		}
		out = append(out, symbolSearchRoot{DeclarationSearchRoot: projectsource.DeclarationSearchRoot{ID: root.ID, Path: root.Path}, order: i})
	}
	if len(out) == 0 {
		return nil, projectsource.ErrSourceNoRoot
	}
	return out, nil
}

// symbolSearchRun shares the file budget across passes.
type symbolSearchRun struct {
	p             projectsource.ProjectSource
	search        projectsource.DeclarationSearch
	matcher       symbolNameMatcher
	caseSensitive bool
	exact         bool
	roots         []symbolSearchRoot
	excludes      []string
	admits        func(rootID, path, name string) bool
	filesLeft     int
	filesOutlined int
	matches       []Match
	fileDigests   map[projectsource.DeclarationFileKey]string
	coverage      projectsource.DeclarationCoverage
	passes        []Pass
}

func (r *symbolSearchRun) pick(file projectsource.DeclarationFile, symbols []projectsource.SourceSymbol, content string) []Match {
	var out []Match
	seen := map[projectsource.SourceSymbol]struct{}{}
	for _, sym := range symbols {
		if sym.Kind == projectsource.SourceSymbolKindHeading {
			continue
		}
		if _, dup := seen[sym]; dup {
			continue
		}
		seen[sym] = struct{}{}
		tier, highlights := r.matcher.match(sym.Name)
		if !r.keeps(sym.Name, tier, highlights) {
			continue
		}
		if r.admits != nil && !r.admits(file.RootID, file.Path, sym.Name) {
			continue
		}
		out = append(out, Match{
			RootID:     file.RootID,
			Path:       file.Path,
			Line:       sym.Line,
			Name:       sym.Name,
			Kind:       sym.Kind,
			Highlights: highlights,
			Signature:  symbolSignature(content, sym.Line),
			tier:       tier,
			rootOrder:  r.rootOrder(file.RootID),
		})
	}
	return out
}

// keeps applies the request's exactness and case to one match.
func (r *symbolSearchRun) keeps(name string, tier symbolMatchTier, highlights []projectsource.SourceTextRange) bool {
	switch {
	case tier == symbolTierNone:
		return false
	case r.caseSensitive && r.exact:
		return tier == symbolTierExactCase
	case r.exact:
		return tier <= symbolTierExact
	case r.caseSensitive:
		return r.matcher.spelledExactly(name, highlights)
	default:
		return true
	}
}

func (r *symbolSearchRun) rootOrder(rootID string) int {
	for _, root := range r.roots {
		if root.ID == rootID {
			return root.order
		}
	}
	return len(r.p.SourceRoots())
}

func (r *symbolSearchRun) countBetterThan(tier symbolMatchTier) int {
	n := 0
	for _, match := range r.matches {
		if match.tier < tier {
			n++
		}
	}
	return n
}

// symbolKindRank orders declarations of one tier: types and classes, then
// functions, methods, and constants.
func symbolKindRank(kind projectsource.SourceSymbolKind) int {
	switch kind {
	case projectsource.SourceSymbolKindType, projectsource.SourceSymbolKindClass:
		return 0
	case projectsource.SourceSymbolKindFunction:
		return 1
	case projectsource.SourceSymbolKindMethod:
		return 2
	case projectsource.SourceSymbolKindConstant:
		return 3
	default:
		return 4
	}
}

func symbolMatchLess(a, b Match) bool {
	if a.tier != b.tier {
		return a.tier < b.tier
	}
	if ak, bk := symbolKindRank(a.Kind), symbolKindRank(b.Kind); ak != bk {
		return ak < bk
	}
	if ad, bd := strings.Count(a.Path, "/"), strings.Count(b.Path, "/"); ad != bd {
		return ad < bd
	}
	if a.Path != b.Path {
		return a.Path < b.Path
	}
	if a.rootOrder != b.rootOrder {
		return a.rootOrder < b.rootOrder
	}
	if a.Line != b.Line {
		return a.Line < b.Line
	}
	return a.Name < b.Name
}

func symbolSignature(content string, line int) string {
	return runeclamp.ClampBytes(projectsource.DeclarationLine(content, line), 512)
}

// tryIndexedDeclarations serves verified declarations from the persistent
// inventory while preserving symbolsearch's exact UI ranking, MaxLimit, wall
// allocations, cancellation propagation, and OutlineFileCap signature-read budget.
func (r *symbolSearchRun) tryIndexedDeclarations(
	ctx context.Context,
	query string,
	limit int,
	wall time.Duration,
	outlineWall time.Duration,
	lookup IndexedDeclarationLookup,
	verifyRevision func(rootPath, relPath, revisionKey string) bool,
) (Result, bool, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, false, err
	}
	started := time.Now()
	discoveryDeadline := started.Add(wall)
	lookupCtx, lookupCancel := context.WithDeadline(ctx, discoveryDeadline)
	found, scanned, err := lookup(lookupCtx, r.discoveryRoots(), query, r.exact, r.caseSensitive)
	lookupErr := lookupCtx.Err()
	lookupCancel()
	if ctx.Err() != nil {
		return Result{}, false, ctx.Err()
	}
	passMatch := projectsource.DeclarationMatchSubstring
	if r.exact {
		passMatch = projectsource.DeclarationMatchWholeWord
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(lookupErr, context.DeadlineExceeded) {
		return Result{
			Symbols: []Match{},
			Coverage: projectsource.DeclarationCoverage{
				Gaps: []projectsource.DeclarationGap{{Reason: projectsource.DeclarationTimeBudget}},
			},
			Passes: []Pass{{
				Match:     passMatch,
				Discovery: time.Since(started),
				Partial:   true,
			}},
		}, true, nil
	}
	if err != nil || !scanned {
		return Result{}, false, nil //nolint:nilerr // fall back to live discovery on lookup failure
	}

	rows := found.Rows

	type dedupKey struct {
		rootID string
		path   string
		line   int
		name   string
		kind   projectsource.SourceSymbolKind
	}
	type indexedMatch struct {
		match       Match
		revisionKey string
	}
	seen := make(map[dedupKey]struct{}, len(rows))
	candidates := make([]indexedMatch, 0, min(len(rows), limit+1))
	for i, row := range rows {
		if i&255 == 0 {
			if err := ctx.Err(); err != nil {
				return Result{}, false, err
			}
			if wall > 0 && time.Now().After(discoveryDeadline) {
				return Result{
					Symbols: []Match{},
					Coverage: projectsource.DeclarationCoverage{
						Gaps: []projectsource.DeclarationGap{{Reason: projectsource.DeclarationTimeBudget}},
					},
					Passes: []Pass{{
						Match:     passMatch,
						Hits:      len(rows),
						Discovery: time.Since(started),
						Partial:   true,
					}},
				}, true, nil
			}
		}
		if row.Kind == projectsource.SourceSymbolKindHeading || row.Name == "" || row.Line < 1 {
			continue
		}
		key := dedupKey{rootID: row.RootID, path: row.Path, line: row.Line, name: row.Name, kind: row.Kind}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		tier, highlights := r.matcher.match(row.Name)
		if !r.keeps(row.Name, tier, highlights) {
			continue
		}
		if r.admits != nil && !r.admits(row.RootID, row.Path, row.Name) {
			continue
		}
		candidates = append(candidates, indexedMatch{
			match: Match{
				RootID:     row.RootID,
				Path:       row.Path,
				Line:       row.Line,
				Name:       row.Name,
				Kind:       row.Kind,
				Highlights: highlights,
				tier:       tier,
				rootOrder:  r.rootOrder(row.RootID),
			},
			revisionKey: row.RevisionKey,
		})
	}
	if err := ctx.Err(); err != nil {
		return Result{}, false, err
	}

	sort.SliceStable(candidates, func(i, j int) bool { return symbolMatchLess(candidates[i].match, candidates[j].match) })
	limited := len(candidates) > limit
	if len(candidates) > limit {
		candidates = candidates[:limit]
	}

	matches := make([]Match, len(candidates))
	revisions := make([]string, len(candidates))
	for i := range candidates {
		matches[i] = candidates[i].match
		revisions[i] = candidates[i].revisionKey
	}

	verified, timedOut, fresh, hydrateErr := r.hydrateIndexedMatches(ctx, matches, revisions, outlineWall, verifyRevision)
	if hydrateErr != nil {
		return Result{}, false, hydrateErr
	}
	if !fresh {
		return Result{}, false, nil
	}
	// Retain only verified hits; never publish an unverified suffix after wall/cap stop.
	matches = matches[:verified]
	if timedOut {
		found.Coverage.Gaps = mergeDeclarationGap(found.Coverage.Gaps, projectsource.DeclarationGap{Reason: projectsource.DeclarationTimeBudget})
	}
	incomplete := found.Coverage.Incomplete()
	return Result{
		Symbols:  matches,
		Coverage: found.Coverage,
		Limited:  limited && !incomplete,
		Passes: []Pass{{
			Match:     passMatch,
			Hits:      len(rows),
			Files:     0,
			Discovery: time.Since(started),
			Partial:   incomplete,
		}},
	}, true, nil
}

func (r *symbolSearchRun) hydrateIndexedMatches(
	ctx context.Context,
	matches []Match,
	revisions []string,
	outlineWall time.Duration,
	verifyRevision func(rootPath, relPath, revisionKey string) bool,
) (verified int, incomplete bool, fresh bool, err error) {
	rootPaths := make(map[string]string, len(r.roots))
	for _, root := range r.roots {
		rootPaths[root.ID] = root.Path
	}
	deadline := time.Now().Add(outlineWall)
	contentCache := make(map[projectsource.DeclarationFileKey]string, min(len(matches), OutlineFileCap))
	filesRead := 0

	for i := range matches {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return verified, true, false, ctxErr
		}
		if outlineWall > 0 && time.Now().After(deadline) {
			return verified, true, true, nil
		}
		key := projectsource.DeclarationFileKey{RootID: matches[i].RootID, Path: matches[i].Path}
		if verifyRevision != nil && revisions[i] != "" && revisions[i] != "draft" {
			if !verifyRevision(rootPaths[key.RootID], key.Path, revisions[i]) {
				return 0, false, false, nil
			}
		}
		content, ok := contentCache[key]
		if !ok {
			if filesRead >= OutlineFileCap {
				verified = i + 1
				continue
			}
			read, readErr := projectsource.ReadProjectSource(r.p, projectsource.SourceReadRequest{
				RootID: key.RootID,
				Path:   key.Path,
			})
			if ctxErr := ctx.Err(); ctxErr != nil {
				return verified, true, false, ctxErr
			}
			filesRead++
			if readErr != nil {
				return 0, false, false, nil //nolint:nilerr // fall back to live outline when file read fails
			}
			content = read.Content
			contentCache[key] = content
		}
		if content == "" {
			return 0, false, false, nil
		}
		sig := symbolSignature(content, matches[i].Line)
		if !containsWholeIdentifier(sig, matches[i].Name) {
			return 0, false, false, nil
		}
		matches[i].Signature = sig
		verified = i + 1
	}
	return verified, incomplete, true, nil
}

func containsWholeIdentifier(line, name string) bool {
	if line == "" || name == "" {
		return false
	}
	offset := 0
	for {
		idx := strings.Index(line[offset:], name)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(name)
		leftOK := start == 0 || !isIdentByte(line[start-1])
		rightOK := end == len(line) || !isIdentByte(line[end])
		if leftOK && rightOK {
			return true
		}
		offset = start + 1
		if offset >= len(line) {
			return false
		}
	}
}

func isIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}
