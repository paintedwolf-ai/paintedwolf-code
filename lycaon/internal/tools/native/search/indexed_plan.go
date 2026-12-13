package search

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
)

// errRetryOrdinary signals that coverage was invalidated before any output or
// frontier side effect occurred, so the caller should run ordinary traversal.
var errRetryOrdinary = errors.New("retry ordinary traversal")

// resolveCatalogScope checks whether dir is eligible for indexed candidate
// traversal under the current PlanMode and watcher coverage.
func resolveCatalogScope(w *walker, dir entry) (catID, catPath, catRel string, ok bool) {
	if w.inv.owners.PlanMode == PlanModeForceOff {
		return "", "", "", false
	}
	catalog := w.inv.owners.Catalog
	if catalog == nil || catalog.Trees == nil || dir.followed {
		return "", "", "", false
	}
	if !dir.bound.Resolved.External {
		root := dir.bound.Resolved.Root
		if root.ID == "" || root.Path == "" {
			return "", "", "", false
		}
		catID, catPath, catRel = root.ID, root.Path, dir.bound.Resolved.ScopeRel
	} else {
		if w.hasRestrictedReadGlobs() || dir.catalog == nil || !dir.catalog.Valid() {
			return "", "", "", false
		}
		catID, catPath, catRel = dir.catalog.RootID, dir.catalog.RootPath, dir.catalog.Rel
	}
	catRel = normalizeCatalogRel(catRel)
	if isVCSRel(catRel) {
		return "", "", "", false
	}
	if w.inv.owners.PlanMode == PlanModeAuto {
		cov := repochange.Coverage(catPath)
		if !cov.Complete || cov.Faulted {
			return "", "", "", false
		}
	}
	return catID, catPath, catRel, true
}

func normalizeCatalogRel(rel string) string {
	rel = strings.TrimPrefix(filepath.ToSlash(rel), "./")
	rel = strings.Trim(rel, "/")
	if rel == "" || rel == "." {
		return "."
	}
	return rel
}

func isVCSRel(rel string) bool {
	for seg := range strings.SplitSeq(rel, "/") {
		if sandbox.IsVCSDirBaseName(seg) {
			return true
		}
	}
	return false
}

func joinCatalogRel(base, child string) string {
	if base == "" || base == "." {
		return child
	}
	if child == "" || child == "." {
		return base
	}
	return base + "/" + child
}

func relUnderRoot(base, full string) string {
	if base == "" || base == "." {
		if full == "." {
			return ""
		}
		return full
	}
	if full == base {
		return ""
	}
	return strings.TrimPrefix(full, base+"/")
}

func relDepth(base, full string) int {
	sub := relUnderRoot(base, full)
	if sub == "" {
		return 0
	}
	return strings.Count(sub, "/") + 1
}

func isDescendantRel(candidate, ancestor string) bool {
	if ancestor == "." {
		return candidate != "."
	}
	return strings.HasPrefix(candidate, ancestor+"/")
}

func coversWholeSubtree(frontiers []sourcecatalog.LiveFrontierScope, subtree string) bool {
	for _, f := range frontiers {
		if f.Path == subtree || isDescendantRel(subtree, f.Path) {
			return true
		}
	}
	return false
}

// appendRootVCSFrontier injects a live frontier for .git under catRel when
// hidden entries are in scope, because sourcecatalog excludes VCS metadata.
func appendRootVCSFrontier(frontiers []sourcecatalog.LiveFrontierScope, catPath, catRel string) ([]sourcecatalog.LiveFrontierScope, bool) {
	gitRel := joinCatalogRel(catRel, ".git")
	for _, f := range frontiers {
		if f.Path == gitRel || isDescendantRel(gitRel, f.Path) {
			return frontiers, true
		}
	}
	gitAbs := filepath.Join(catPath, filepath.FromSlash(gitRel))
	if _, err := os.Lstat(gitAbs); err != nil {
		return frontiers, false
	}
	out := append(slices.Clone(frontiers), sourcecatalog.LiveFrontierScope{
		Path:   gitRel,
		Reason: sourcecatalog.FrontierUnindexedBoundary,
		Detail: "vcs metadata",
	})
	slices.SortFunc(out, func(a, b sourcecatalog.LiveFrontierScope) int {
		if cmp := sourcecatalog.CompareTraversalOrder(a.Path, b.Path); cmp != 0 {
			return cmp
		}
		return strings.Compare(string(a.Reason), string(b.Reason))
	})
	return out, true
}

// isRecoveryExcluded mirrors BoundDir.VisibleChild for a root-relative path.
func isRecoveryExcluded(rootPath, rel string) bool {
	if !strings.Contains(rel, settingsoverlay.DirName()) {
		return false
	}
	abs := filepath.Join(rootPath, filepath.FromSlash(rel))
	return settingsoverlay.HasRecoverySegment(abs) || settingsoverlay.IsRecoveryOnlyDir(abs)
}

func maxTraversalCursor(a, b string) string {
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	if sourcecatalog.CompareTraversalOrder(a, b) >= 0 {
		return a
	}
	return b
}

// mergeCandidatesAndFrontiers streams pages from it and merges disjoint live
// frontier scopes in exact component-wise traversal order. When NextPage
// reports ErrCoverageInvalidated, it returns errRetryOrdinary if nothing has
// been emitted or walked yet, or adopts the full updated Frontier() with a
// monotonic ResumeAfter cursor so already-emitted output and already-consumed
// frontiers are never repeated.
func mergeCandidatesAndFrontiers(
	it *sourcecatalog.PathCandidateIterator,
	w *walker,
	catRel string,
	initialFrontiers []sourcecatalog.LiveFrontierScope,
	started *bool,
	highWater *string,
	onCandidate func(sourcecatalog.PathCandidate) error,
	onFrontier func(sourcecatalog.LiveFrontierScope) error,
) (resumed bool, err error) {
	frontiers := slices.Clone(initialFrontiers)
	fIdx := 0
	var page []sourcecatalog.PathCandidate
	pIdx := 0
	pageNum := 0
	eof := false

	adoptInvalidatedFrontiers := func() {
		cursor := maxTraversalCursor(*highWater, it.LastEmittedPath())
		latest := it.Frontier()
		remaining := make([]sourcecatalog.LiveFrontierScope, 0, len(latest))
		for _, f := range latest {
			effResume := maxTraversalCursor(f.ResumeAfter, cursor)
			if effResume != "" &&
				sourcecatalog.CompareTraversalOrder(f.Path, effResume) <= 0 &&
				f.Path != catRel &&
				!isDescendantRel(effResume, f.Path) {
				continue
			}
			f.ResumeAfter = effResume
			remaining = append(remaining, f)
		}
		slices.SortFunc(remaining, func(a, b sourcecatalog.LiveFrontierScope) int {
			if cmp := sourcecatalog.CompareTraversalOrder(a.Path, b.Path); cmp != 0 {
				return cmp
			}
			return strings.Compare(string(a.Reason), string(b.Reason))
		})
		frontiers = append(frontiers[:fIdx], remaining...)
	}

	coveredByFrontier := func(candPath string) bool {
		if fIdx > 0 {
			prev := frontiers[fIdx-1]
			if candPath == prev.Path || isDescendantRel(candPath, prev.Path) {
				return true
			}
		}
		if fIdx < len(frontiers) {
			cur := frontiers[fIdx]
			if candPath == cur.Path || isDescendantRel(candPath, cur.Path) {
				return true
			}
		}
		return false
	}

	for {
		if err := w.inv.ctx.Err(); err != nil {
			return resumed, err
		}
		if pIdx >= len(page) && !eof {
			next, nextErr := it.NextPage(w.inv.ctx)
			if nextErr != nil {
				if errors.Is(nextErr, sourcecatalog.ErrCoverageInvalidated) {
					if !*started {
						return false, errRetryOrdinary
					}
					resumed = true
					eof = true
					page = nil
					pIdx = 0
					adoptInvalidatedFrontiers()
					continue
				}
				return resumed, nextErr
			}
			if len(next) == 0 {
				eof = true
				page = nil
			} else {
				page = next
				pIdx = 0
				pageNum++
				if hook := w.inv.owners.onIndexedPage; hook != nil {
					hook(pageNum)
				}
			}
		}
		hasCand := pIdx < len(page)
		hasFront := fIdx < len(frontiers)
		if !hasCand && !hasFront {
			return resumed, nil
		}
		if hasCand {
			cand := page[pIdx]
			if coveredByFrontier(cand.Path) {
				pIdx++
				continue
			}
			if !hasFront || sourcecatalog.CompareTraversalOrder(cand.Path, frontiers[fIdx].Path) < 0 {
				pIdx++
				*highWater = maxTraversalCursor(*highWater, cand.Path)
				if err := onCandidate(cand); err != nil {
					return resumed, err
				}
				continue
			}
		}
		front := frontiers[fIdx]
		fIdx++
		*started = true
		if front.ResumeAfter == "" {
			*highWater = maxTraversalCursor(*highWater, front.Path)
		}
		if err := onFrontier(front); err != nil {
			return resumed, err
		}
	}
}

// globAnalysis holds necessary literal conditions extracted from one shell glob.
type globAnalysis struct {
	exact          string
	prefix         string
	literals       []string
	longestLiteral string
}

func analyzeGlob(pat string) globAnalysis {
	var out globAnalysis
	var cur strings.Builder
	hasMeta := false
	prefixDone := false

	flush := func() {
		if cur.Len() == 0 {
			return
		}
		s := cur.String()
		out.literals = append(out.literals, s)
		if len(s) > len(out.longestLiteral) {
			out.longestLiteral = s
		}
		if !prefixDone {
			out.prefix = s
		}
		cur.Reset()
	}

	for i := 0; i < len(pat); {
		ch := pat[i]
		switch ch {
		case '\\':
			if i+1 < len(pat) {
				cur.WriteByte(pat[i+1])
				i += 2
				continue
			}
			hasMeta = true
			flush()
			prefixDone = true
			i++
		case '*', '?':
			hasMeta = true
			flush()
			prefixDone = true
			i++
		case '[':
			hasMeta = true
			flush()
			prefixDone = true
			j := i + 1
			if j < len(pat) && (pat[j] == '!' || pat[j] == '^') {
				j++
			}
			if j < len(pat) && pat[j] == ']' {
				j++
			}
			closed := false
			for j < len(pat) {
				if pat[j] == '\\' && j+1 < len(pat) {
					j += 2
					continue
				}
				if pat[j] == '[' && j+1 < len(pat) && (pat[j+1] == ':' || pat[j+1] == '=' || pat[j+1] == '.') {
					delim := pat[j+1]
					k := j + 2
					nestedClosed := false
					for k+1 < len(pat) {
						if pat[k] == delim && pat[k+1] == ']' {
							k += 2
							nestedClosed = true
							break
						}
						k++
					}
					if !nestedClosed {
						return out
					}
					j = k
					continue
				}
				if pat[j] == ']' {
					j++
					closed = true
					break
				}
				j++
			}
			if !closed {
				return out
			}
			i = j
		default:
			cur.WriteByte(ch)
			i++
		}
	}
	flush()
	if !hasMeta {
		out.exact = out.prefix
	}
	return out
}

// commonGlobLiteral returns a non-empty literal substring shared by every glob
// in patterns, or "" if no non-trivial common literal exists.
func commonGlobLiteral(patterns []string) string {
	if len(patterns) == 0 {
		return ""
	}
	first := analyzeGlob(patterns[0])
	if len(first.literals) == 0 {
		return ""
	}
	if len(patterns) == 1 {
		return first.longestLiteral
	}
	allLits := make([][]string, len(patterns))
	allLits[0] = first.literals
	for i := 1; i < len(patterns); i++ {
		a := analyzeGlob(patterns[i])
		if len(a.literals) == 0 {
			return ""
		}
		allLits[i] = a.literals
	}
	best := ""
	for _, cand := range first.literals {
		for start := 0; start < len(cand); start++ {
			for end := len(cand); end > start+len(best); end-- {
				sub := cand[start:end]
				if len(sub) < 2 {
					continue
				}
				matchedAll := true
				for i := 1; i < len(allLits); i++ {
					if !slices.ContainsFunc(allLits[i], func(lit string) bool { return strings.Contains(lit, sub) }) {
						matchedAll = false
						break
					}
				}
				if matchedAll {
					best = sub
					break
				}
			}
		}
	}
	return best
}

func (r *grepRun) buildRgCandidateQuery(dir entry, catRel string) sourcecatalog.PathCandidateQuery {
	q := sourcecatalog.PathCandidateQuery{
		Scope: sourcecatalog.FileScope{
			Audience:      sourcecatalog.HumanAudience,
			IncludeHidden: r.selection.hidden,
		},
		SubtreePrefix:         catRel,
		Kinds:                 []sourcecatalog.EntryKind{sourcecatalog.EntryKindRegular},
		FollowSymlinks:        r.follow,
		BasenameCaseSensitive: true,
		LiteralsCaseSensitive: true,
		PageSize:              r.inv.owners.indexedPageSize,
	}

	var posGlobs []rgGlob
	for _, g := range r.selection.globs {
		if !g.exclude {
			posGlobs = append(posGlobs, g)
		}
	}
	if len(posGlobs) == 1 {
		g := posGlobs[0]
		if !g.anchored {
			a := analyzeGlob(g.raw)
			switch {
			case a.exact != "":
				q.BasenameExact = a.exact
			case a.prefix != "":
				q.BasenamePrefix = a.prefix
				if a.longestLiteral != "" && a.longestLiteral != a.prefix {
					q.RequiredLiterals = append(q.RequiredLiterals, a.longestLiteral)
				}
			case a.longestLiteral != "":
				q.RequiredLiterals = append(q.RequiredLiterals, a.longestLiteral)
			}
		} else if !strings.Contains(dir.display, "..") && !strings.Contains(g.raw, "..") {
			if lit := pathGlobNecessaryLiteral(g.raw); lit != "" {
				q.RequiredLiterals = append(q.RequiredLiterals, lit)
			}
		}
	} else if len(posGlobs) > 1 {
		allUnanchored := true
		raws := make([]string, len(posGlobs))
		for i, g := range posGlobs {
			if g.anchored {
				allUnanchored = false
				break
			}
			raws[i] = g.raw
		}
		if allUnanchored {
			if lit := commonGlobLiteral(raws); lit != "" {
				q.RequiredLiterals = append(q.RequiredLiterals, lit)
			}
		}
	}

	if typeNames := r.inv.values("-t"); len(typeNames) > 0 {
		var globs []string
		for _, name := range typeNames {
			globs = append(globs, rgTypes[name]...)
		}
		if lit := commonGlobLiteral(globs); lit != "" {
			q.RequiredLiterals = append(q.RequiredLiterals, lit)
		}
	}

	return q
}

func pathGlobNecessaryLiteral(pat string) string {
	trimmed := strings.TrimPrefix(pat, "./")
	trimmed = strings.TrimPrefix(trimmed, "/")
	if trimmed == "" || strings.Contains(trimmed, "..") || strings.Contains(trimmed, "//") {
		return ""
	}
	a := analyzeGlob(trimmed)
	best := ""
	for _, lit := range a.literals {
		lit = strings.TrimPrefix(lit, "./")
		if len(lit) > len(best) {
			best = lit
		}
	}
	return best
}

// walkIndexedFileList executes rg --files for one directory operand using the
// catalog candidate iterator merged with disjoint live frontiers. Returns
// (false, nil) when the operand should fall back to the ordinary walker.
func (r *grepRun) walkIndexedFileList(dir entry) (bool, error) {
	catID, catPath, catRel, ok := resolveCatalogScope(r.walker, dir)
	if !ok {
		return false, nil
	}
	query := r.buildRgCandidateQuery(dir, catRel)
	it, status, err := r.inv.owners.Catalog.Trees.OpenPathCandidates(
		r.inv.ctx,
		r.inv.tc.Identity.ProjectID,
		sourcecatalog.Root{ID: catID, Path: catPath},
		0,
		query,
	)
	if err != nil {
		return false, err
	}
	defer func() { _ = it.Close() }()
	if status.State != sourcecatalog.StateReady || it.Proof().Retired || coversWholeSubtree(it.Frontier(), catRel) {
		return false, nil
	}

	logicalCount, measured, err := it.SubtreeEntryCount(r.inv.ctx)
	if err != nil {
		return false, err
	}
	if !measured {
		return false, nil
	}

	filter, err := r.walker.filter(dir.bound)
	if err != nil {
		return true, err
	}
	frontiers := it.Frontier()
	if r.selection.hidden {
		frontiers, _ = appendRootVCSFrontier(frontiers, catPath, catRel)
	}

	if r.walker.maximum > 0 {
		if r.walker.logicalVisited+logicalCount > r.walker.maximum {
			return false, nil
		}
		// For multi-operand rg --files, when pruning (ignore/hidden/dir-globs/
		// read-filter) or live frontiers make logicalCount inexact for this
		// operand, later operands may span a different/larger root, an external
		// authorized directory, or unindexed live-only subtrees whose visits
		// cannot be bounded from this iterator. Use ordinary traversal so exact
		// limit crossings, output prefixes, statuses, and diagnostics match.
		hasNegGlob := slices.ContainsFunc(r.selection.globs, func(g rgGlob) bool { return g.exclude })
		hasPruning := !r.selection.hidden || (r.selection.unrestricted == 0 && !r.selection.noIgnore) ||
			len(r.selection.excludeDirs) > 0 || len(r.selection.includeDirs) > 0 || hasNegGlob || filter != nil
		if len(r.operands) > 1 && (hasPruning || len(frontiers) > 0) {
			return false, nil
		}
	}

	admitAncestors := r.newIndexedAncestorAdmitter(dir, catPath, catRel, filter)

	started := false
	highWater := ""
	frontierLogicalBefore := r.walker.logicalVisited

	onCandidate := func(cand sourcecatalog.PathCandidate) error {
		return r.evalIndexedRgCandidate(dir, catPath, catRel, filter, admitAncestors, cand, &started)
	}
	onFrontier := func(front sourcecatalog.LiveFrontierScope) error {
		return r.visitIndexedRgFrontier(it, dir, catPath, catRel, filter, admitAncestors, front)
	}

	resumed, err := mergeCandidatesAndFrontiers(it, r.walker, catRel, frontiers, &started, &highWater, onCandidate, onFrontier)
	if errors.Is(err, errRetryOrdinary) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	if !resumed {
		frontierSpent := r.walker.logicalVisited - frontierLogicalBefore
		if remaining := logicalCount - frontierSpent; remaining > 0 {
			if err := r.walker.chargeLogical(remaining); err != nil {
				return true, err
			}
		}
	}
	r.walker.work.indexedPlans++
	stats := it.Stats()
	r.walker.work.indexedRows += stats.QueryRowsExamined
	r.walker.work.indexedCandidates += stats.QueryRowsReturned
	r.walker.work.indexedFrontiers += stats.FrontierScopes
	return true, nil
}

func (r *grepRun) newIndexedAncestorAdmitter(dir entry, catPath, catRel string, filter func(string, bool) bool) func(string) (bool, error) {
	dirAdmit := map[string]bool{}
	return func(targetRel string) (bool, error) {
		sub := relUnderRoot(catRel, targetRel)
		if sub == "" {
			return true, nil
		}
		parts := strings.Split(sub, "/")
		if len(parts) <= 1 {
			return true, nil
		}
		curRel := catRel
		curDisp := dir.display
		for _, seg := range parts[:len(parts)-1] {
			curRel = joinCatalogRel(curRel, seg)
			curDisp = joinDisplay(curDisp, seg)
			if cached, seen := dirAdmit[curRel]; seen {
				if !cached {
					return false, nil
				}
				continue
			}
			if isRecoveryExcluded(catPath, curRel) || (filter != nil && !filter(curRel, true)) {
				dirAdmit[curRel] = false
				return false, nil
			}
			ancEntry := syntheticEntry(dir, curRel, curDisp, seg, fs.ModeDir|0o755, false)
			admitted, err := r.selection.admit(ancEntry)
			if err != nil {
				return false, err
			}
			dirAdmit[curRel] = admitted
			if !admitted {
				return false, nil
			}
		}
		return true, nil
	}
}

func (r *grepRun) evalIndexedRgCandidate(
	dir entry,
	catPath, catRel string,
	filter func(string, bool) bool,
	admitAncestors func(string) (bool, error),
	cand sourcecatalog.PathCandidate,
	started *bool,
) error {
	if r.stopped || cand.Path == catRel {
		return nil
	}
	if cand.Kind != sourcecatalog.EntryKindRegular && cand.Kind != sourcecatalog.EntryKindUnknown {
		return nil
	}
	if (cand.AgentMetadata || strings.Contains(cand.Path, settingsoverlay.DirName())) && isRecoveryExcluded(catPath, cand.Path) {
		return nil
	}
	ancOK, err := admitAncestors(cand.Path)
	if err != nil || !ancOK {
		return err
	}
	if cand.Kind == sourcecatalog.EntryKindRegular {
		if filter != nil && !filter(cand.Path, false) {
			return nil
		}
	} else if !entryMayBeRead(filter, cand.Path) {
		return nil
	}
	r.walker.visitPhysical()
	sub := relUnderRoot(catRel, cand.Path)
	display := joinDisplay(dir.display, sub)
	var ce entry
	if cand.Kind == sourcecatalog.EntryKindRegular {
		ce = syntheticEntry(dir, cand.Path, display, cand.Name, 0o644, false)
	} else {
		bound, st, bindErr := r.inv.paths.BindEntry(r.inv.ctx, display)
		r.walker.work.metadata++
		if bindErr != nil {
			if _, ok := ordinary(bindErr); ok {
				return nil
			}
			return bindErr
		}
		if !st.Mode.IsRegular() || st.Mode&fs.ModeSymlink != 0 {
			return nil
		}
		if filter != nil && !filter(bound.Resolved.ScopeRel, false) {
			return nil
		}
		ce = entry{display: display, name: cand.Name, bound: bound, stat: st, depth: relDepth(catRel, cand.Path), start: dir.start}
	}
	admitted, err := r.selection.admit(ce)
	if err != nil || !admitted {
		return err
	}
	if _, err := r.inv.out.w.Write(nil); err != nil {
		return err
	}
	*started = true
	return r.inv.out.text(display, r.nameEnd("\n"))
}

func (r *grepRun) visitIndexedRgFrontier(
	it *sourcecatalog.PathCandidateIterator,
	dir entry,
	catPath, catRel string,
	filter func(string, bool) bool,
	admitAncestors func(string) (bool, error),
	front sourcecatalog.LiveFrontierScope,
) error {
	if r.stopped {
		return nil
	}
	if front.Path == catRel && front.ResumeAfter != "" {
		it.RecordFrontierVisit(1)
		return r.walkResume(dir, map[[2]uint64]bool{}, catRel, front.ResumeAfter)
	}
	if isRecoveryExcluded(catPath, front.Path) {
		return nil
	}
	ancOK, err := admitAncestors(front.Path)
	if err != nil || !ancOK {
		return err
	}
	if !entryMayBeRead(filter, front.Path) {
		return nil
	}
	frontDisp := joinDisplay(dir.display, relUnderRoot(catRel, front.Path))
	it.RecordFrontierVisit(1)
	fe, err := r.walker.operand(frontDisp, r.follow)
	if err != nil {
		if _, ok := ordinary(err); ok {
			return nil
		}
		return err
	}
	if fe.link && !r.follow {
		return nil
	}
	if filter != nil && !filter(fe.bound.Resolved.ScopeRel, fe.dir()) {
		return nil
	}
	admitted, err := r.selection.admit(fe)
	if err != nil || !admitted {
		return err
	}
	switch {
	case fe.dir():
		ancestors := r.frontierAncestors(dir, catRel, front.Path)
		if front.ResumeAfter != "" {
			return r.walkResume(fe, ancestors, catRel, front.ResumeAfter)
		}
		return r.walk(fe, ancestors)
	case fe.file():
		if front.ResumeAfter != "" && sourcecatalog.CompareTraversalOrder(front.Path, front.ResumeAfter) <= 0 {
			return nil
		}
		return r.searchFile(fe, r.forcedNames(true), true)
	}
	return nil
}

// walkResume walks dir in ordinary byte order, skipping entries <= resumeAfter
// while descending into ancestors of resumeAfter so mid-iteration invalidation
// never duplicates already-emitted output or re-walks consumed frontiers.
func (r *grepRun) walkResume(dir entry, ancestors map[[2]uint64]bool, catRel, resumeAfter string) error {
	inv := r.inv
	if id, ok := identity(dir.stat); ok {
		if ancestors[id] {
			inv.warn(r.quietErrors, "%s: warning: recursive directory loop", displayOr(dir.display))
			return nil
		}
		ancestors[id] = true
		defer delete(ancestors, id)
	}
	children, release, err := r.walker.children(dir, r.follow)
	defer release()
	if err != nil {
		if reason, ok := ordinary(err); ok {
			inv.fail(r.quietErrors, "%s: %s", displayOr(dir.display), reason)
			return nil
		}
		return err
	}
	for _, child := range children {
		if r.stopped {
			return nil
		}
		if _, err := r.inv.out.w.Write(nil); err != nil {
			return err
		}
		if child.link && !r.follow {
			continue
		}
		childRel := normalizeCatalogRel(child.bound.Resolved.ScopeRel)
		cmp := sourcecatalog.CompareTraversalOrder(childRel, resumeAfter)
		if cmp <= 0 {
			if child.dir() && isDescendantRel(resumeAfter, childRel) {
				admitted, err := r.selection.admit(child)
				if err != nil {
					return err
				}
				if admitted {
					if err := r.walkResume(child, ancestors, catRel, resumeAfter); err != nil {
						return err
					}
				}
			}
			continue
		}
		admitted, err := r.selection.admit(child)
		if err != nil {
			return err
		}
		if !admitted {
			continue
		}
		switch {
		case child.dir():
			if err := r.walk(child, ancestors); err != nil {
				return err
			}
		case child.file():
			if err := r.searchFile(child, r.forcedNames(true), true); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *grepRun) frontierAncestors(dir entry, catRel, frontRel string) map[[2]uint64]bool {
	ancestors := map[[2]uint64]bool{}
	if id, ok := identity(dir.stat); ok {
		ancestors[id] = true
	}
	if !r.follow {
		return ancestors
	}
	sub := relUnderRoot(catRel, frontRel)
	parts := strings.Split(sub, "/")
	if len(parts) <= 1 {
		return ancestors
	}
	curDisp := dir.display
	for _, seg := range parts[:len(parts)-1] {
		curDisp = joinDisplay(curDisp, seg)
		if b, err := r.inv.paths.Bind(r.inv.ctx, curDisp, false); err == nil && !b.Null {
			if st, err := b.Stat(true); err == nil {
				if id, ok := identity(st); ok {
					ancestors[id] = true
				}
			}
		}
	}
	return ancestors
}

func syntheticEntry(root entry, scopeRel, display, name string, mode fs.FileMode, link bool) entry {
	bound := root.bound
	bound.Resolved.ScopeRel = scopeRel
	bound.Resolved.DisplayPath = display
	if bound.Resolved.Root.Path != "" {
		bound.Resolved.Abs = filepath.Join(bound.Resolved.Root.Path, filepath.FromSlash(scopeRel))
	}
	return entry{
		display: display,
		name:    name,
		bound:   bound,
		stat:    fseffect.EntryStat{Mode: mode},
		start:   root.start,
		link:    link,
	}
}

// findIndexPlan describes a classified read-only conjunction for find.
type findIndexPlan struct {
	hasKind    bool
	kinds      map[sourcecatalog.EntryKind]struct{}
	namePreds  []findGlobPred
	pathPreds  []findGlobPred
	impossible bool
}

type findGlobPred struct {
	pattern       string
	caseSensitive bool
}

// classifyFindPlan admits read-only conjunctions of -name/-iname/-path/-ipath,
// -type f/d/l, -mindepth/-maxdepth, and -print/-print0 (or default print).
// Unhandled expressions, follow modes, depth-first/xdev, -prune, -exec,
// -delete, OR/NOT, or metadata predicates without proof return (zero, false).
func classifyFindPlan(r *findRun) (findIndexPlan, bool) {
	if r.followAll || r.followArgs || r.depthFirst || r.sameDevice || len(r.batches) > 0 {
		return findIndexPlan{}, false
	}
	if r.expr == nil {
		return findIndexPlan{}, false
	}
	plan := findIndexPlan{}
	seenAction := false
	var walk func(*findNode) bool
	walk = func(n *findNode) bool {
		if n == nil {
			return false
		}
		switch n.op {
		case "and":
			return walk(n.left) && walk(n.right)
		case "primary":
			switch n.key {
			case "-print", "-print0":
				seenAction = true
				return true
			case "-mindepth", "-maxdepth":
				return true
			case "-name", "-iname":
				if !seenAction {
					plan.namePreds = append(plan.namePreds, findGlobPred{
						pattern:       n.value,
						caseSensitive: n.key == "-name",
					})
				}
				return true
			case "-path", "-ipath":
				if !seenAction {
					plan.pathPreds = append(plan.pathPreds, findGlobPred{
						pattern:       n.value,
						caseSensitive: n.key == "-path",
					})
				}
				return true
			case "-type":
				var k sourcecatalog.EntryKind
				switch n.value {
				case "f":
					k = sourcecatalog.EntryKindRegular
				case "d":
					k = sourcecatalog.EntryKindDir
				case "l":
					k = sourcecatalog.EntryKindSymlink
				default:
					return false
				}
				if !seenAction {
					if !plan.hasKind {
						plan.hasKind = true
						plan.kinds = map[sourcecatalog.EntryKind]struct{}{k: {}}
					} else if _, ok := plan.kinds[k]; !ok {
						plan.kinds = map[sourcecatalog.EntryKind]struct{}{}
						plan.impossible = true
					}
				}
				return true
			default:
				return false
			}
		default:
			return false
		}
	}
	if !walk(r.expr) {
		return findIndexPlan{}, false
	}
	return plan, true
}

func (p findIndexPlan) buildQuery(catRel, display string, minDepth, maxDepth, pageSize int) sourcecatalog.PathCandidateQuery {
	baseDepth := 0
	if catRel != "." {
		baseDepth = strings.Count(catRel, "/") + 1
	}
	q := sourcecatalog.PathCandidateQuery{
		Scope: sourcecatalog.FileScope{
			Audience:      sourcecatalog.HumanAudience,
			IncludeHidden: true,
		},
		SubtreePrefix:         catRel,
		MinDepth:              baseDepth + max(1, minDepth),
		BasenameCaseSensitive: true,
		LiteralsCaseSensitive: true,
		PageSize:              pageSize,
	}
	if maxDepth >= 0 {
		q.HasMaxDepth = true
		q.MaxDepth = baseDepth + maxDepth
	}
	if p.hasKind && !p.impossible {
		for k := range p.kinds {
			q.Kinds = append(q.Kinds, k)
		}
	}
	for _, pred := range p.namePreds {
		a := analyzeGlob(pred.pattern)
		switch {
		case a.exact != "" && q.BasenameExact == "":
			q.BasenameExact = a.exact
			q.BasenameCaseSensitive = pred.caseSensitive
		case a.prefix != "" && q.BasenamePrefix == "" && q.BasenameExact == "":
			q.BasenamePrefix = a.prefix
			q.BasenameCaseSensitive = pred.caseSensitive
			if a.longestLiteral != "" && a.longestLiteral != a.prefix {
				q.RequiredLiterals = append(q.RequiredLiterals, a.longestLiteral)
				if !pred.caseSensitive {
					q.LiteralsCaseSensitive = false
				}
			}
		case a.longestLiteral != "":
			q.RequiredLiterals = append(q.RequiredLiterals, a.longestLiteral)
			if !pred.caseSensitive {
				q.LiteralsCaseSensitive = false
			}
		}
	}
	if !strings.Contains(display, "..") {
		for _, pred := range p.pathPreds {
			if lit := pathGlobNecessaryLiteral(pred.pattern); lit != "" {
				q.RequiredLiterals = append(q.RequiredLiterals, lit)
				if !pred.caseSensitive {
					q.LiteralsCaseSensitive = false
				}
			}
		}
	}
	return q
}

// visitIndexed executes a classified read-only find over one directory start
// using the catalog candidate iterator merged with disjoint live frontiers and
// the proven-kind matrix for non-following -type f/d/l.
func (r *findRun) visitIndexed(rootEntry entry, plan findIndexPlan) (bool, error) {
	catID, catPath, catRel, ok := resolveCatalogScope(r.walker, rootEntry)
	if !ok {
		return false, nil
	}
	query := plan.buildQuery(catRel, rootEntry.display, r.minDepth, r.maxDepth, r.inv.owners.indexedPageSize)
	it, status, err := r.inv.owners.Catalog.Trees.OpenPathCandidates(
		r.inv.ctx,
		r.inv.tc.Identity.ProjectID,
		sourcecatalog.Root{ID: catID, Path: catPath},
		0,
		query,
	)
	if err != nil {
		return false, err
	}
	defer func() { _ = it.Close() }()
	if status.State != sourcecatalog.StateReady || it.Proof().Retired || coversWholeSubtree(it.Frontier(), catRel) {
		return false, nil
	}

	logicalCount, measured, err := it.SubtreeEntryCount(r.inv.ctx)
	if err != nil {
		return false, err
	}
	if !measured {
		return false, nil
	}
	if r.walker.maximum > 0 && r.walker.logicalVisited+logicalCount > r.walker.maximum {
		return false, nil
	}

	filter, err := r.walker.filter(rootEntry.bound)
	if err != nil {
		return true, err
	}
	if err := r.inv.ctx.Err(); err != nil {
		return true, err
	}
	if !r.actions {
		if _, err := r.inv.out.w.Write(nil); err != nil {
			return true, err
		}
	}

	outBefore := r.inv.out.written
	// Evaluate the starting directory itself (depth 0).
	if 0 >= r.minDepth && (r.maxDepth < 0 || 0 <= r.maxDepth) {
		if _, err := r.expr.eval(r, rootEntry); err != nil {
			return true, err
		}
	}
	if r.maxDepth == 0 {
		r.walker.work.indexedPlans++
		return true, nil
	}

	frontiers, _ := appendRootVCSFrontier(it.Frontier(), catPath, catRel)

	ancestorsAllowed := newFindAncestorChecker(catPath, catRel, filter)

	started := r.inv.out.written > outBefore
	highWater := ""
	if started {
		highWater = catRel
	}
	frontierLogicalBefore := r.walker.logicalVisited

	onCandidate := func(cand sourcecatalog.PathCandidate) error {
		return r.evalIndexedFindCandidate(rootEntry, plan, catPath, catRel, filter, ancestorsAllowed, cand, &started)
	}
	onFrontier := func(front sourcecatalog.LiveFrontierScope) error {
		return r.visitIndexedFindFrontier(it, rootEntry, catPath, catRel, filter, ancestorsAllowed, front)
	}

	resumed, err := mergeCandidatesAndFrontiers(it, r.walker, catRel, frontiers, &started, &highWater, onCandidate, onFrontier)
	if errors.Is(err, errRetryOrdinary) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	if !resumed {
		frontierSpent := r.walker.logicalVisited - frontierLogicalBefore
		if remaining := logicalCount - frontierSpent; remaining > 0 {
			if err := r.walker.chargeLogical(remaining); err != nil {
				return true, err
			}
		}
	}
	r.walker.work.indexedPlans++
	stats := it.Stats()
	r.walker.work.indexedRows += stats.QueryRowsExamined
	r.walker.work.indexedCandidates += stats.QueryRowsReturned
	r.walker.work.indexedFrontiers += stats.FrontierScopes
	return true, nil
}

func newFindAncestorChecker(catPath, catRel string, filter func(string, bool) bool) func(string) bool {
	ancFilterMemo := map[string]bool{}
	return func(targetRel string) bool {
		sub := relUnderRoot(catRel, targetRel)
		if sub == "" {
			return true
		}
		parts := strings.Split(sub, "/")
		if len(parts) <= 1 {
			return true
		}
		curRel := catRel
		for _, seg := range parts[:len(parts)-1] {
			curRel = joinCatalogRel(curRel, seg)
			if cached, seen := ancFilterMemo[curRel]; seen {
				if !cached {
					return false
				}
				continue
			}
			allowed := !isRecoveryExcluded(catPath, curRel) && (filter == nil || filter(curRel, true))
			ancFilterMemo[curRel] = allowed
			if !allowed {
				return false
			}
		}
		return true
	}
}

func (r *findRun) evalIndexedFindCandidate(
	rootEntry entry,
	plan findIndexPlan,
	catPath, catRel string,
	filter func(string, bool) bool,
	ancestorsAllowed func(string) bool,
	cand sourcecatalog.PathCandidate,
	started *bool,
) error {
	if cand.Path == catRel || plan.impossible {
		return nil
	}
	depth := relDepth(catRel, cand.Path)
	if depth < r.minDepth || (r.maxDepth >= 0 && depth > r.maxDepth) {
		return nil
	}
	if (cand.AgentMetadata || strings.Contains(cand.Path, settingsoverlay.DirName())) && isRecoveryExcluded(catPath, cand.Path) {
		return nil
	}
	if !ancestorsAllowed(cand.Path) {
		return nil
	}
	sub := relUnderRoot(catRel, cand.Path)
	display := joinDisplay(rootEntry.display, sub)

	ce, keep, err := r.buildIndexedFindEntry(rootEntry, filter, cand, display, depth)
	if err != nil || !keep {
		return err
	}
	if err := r.inv.ctx.Err(); err != nil {
		return err
	}
	if !r.actions {
		if _, err := r.inv.out.w.Write(nil); err != nil {
			return err
		}
	}
	writtenBefore := r.inv.out.written
	_, err = r.expr.eval(r, ce)
	if r.inv.out.written > writtenBefore {
		*started = true
	}
	return err
}

func (r *findRun) buildIndexedFindEntry(
	rootEntry entry,
	filter func(string, bool) bool,
	cand sourcecatalog.PathCandidate,
	display string,
	depth int,
) (entry, bool, error) {
	switch cand.Kind {
	case sourcecatalog.EntryKindRegular:
		if filter != nil && !filter(cand.Path, false) {
			return entry{}, false, nil
		}
		r.walker.visitPhysical()
		ce := syntheticEntry(rootEntry, cand.Path, display, cand.Name, 0o644, false)
		ce.depth = depth
		return ce, true, nil
	case sourcecatalog.EntryKindDir:
		if filter != nil && !filter(cand.Path, true) {
			return entry{}, false, nil
		}
		r.walker.visitPhysical()
		ce := syntheticEntry(rootEntry, cand.Path, display, cand.Name, fs.ModeDir|0o755, false)
		ce.depth = depth
		return ce, true, nil
	case sourcecatalog.EntryKindSymlink:
		if filter != nil && !filter(cand.Path, false) {
			return entry{}, false, nil
		}
		r.walker.visitPhysical()
		ce := syntheticEntry(rootEntry, cand.Path, display, cand.Name, fs.ModeSymlink|0o777, true)
		ce.depth = depth
		return ce, true, nil
	default:
		if !entryMayBeRead(filter, cand.Path) {
			return entry{}, false, nil
		}
		r.walker.visitPhysical()
		bound, st, bindErr := r.inv.paths.BindEntry(r.inv.ctx, display)
		r.walker.work.metadata++
		if bindErr != nil {
			if _, ok := ordinary(bindErr); ok {
				return entry{}, false, nil
			}
			return entry{}, false, bindErr
		}
		if filter != nil && !filter(bound.Resolved.ScopeRel, st.Mode.IsDir()) {
			return entry{}, false, nil
		}
		return entry{
			display: display,
			name:    cand.Name,
			bound:   bound,
			stat:    st,
			depth:   depth,
			start:   rootEntry.start,
			link:    st.Mode&fs.ModeSymlink != 0,
		}, true, nil
	}
}

func (r *findRun) visitIndexedFindFrontier(
	it *sourcecatalog.PathCandidateIterator,
	rootEntry entry,
	catPath, catRel string,
	filter func(string, bool) bool,
	ancestorsAllowed func(string) bool,
	front sourcecatalog.LiveFrontierScope,
) error {
	if front.Path == catRel && front.ResumeAfter != "" {
		it.RecordFrontierVisit(1)
		return r.visitResume(rootEntry, catRel, front.ResumeAfter)
	}
	depth := relDepth(catRel, front.Path)
	if r.maxDepth >= 0 && depth > r.maxDepth {
		return nil
	}
	if isRecoveryExcluded(catPath, front.Path) || !ancestorsAllowed(front.Path) {
		return nil
	}
	if !entryMayBeRead(filter, front.Path) {
		return nil
	}
	frontDisp := joinDisplay(rootEntry.display, relUnderRoot(catRel, front.Path))
	it.RecordFrontierVisit(1)
	fe, err := r.walker.operand(frontDisp, false)
	if err != nil {
		if _, ok := ordinary(err); ok {
			return nil
		}
		return err
	}
	if filter != nil && !filter(fe.bound.Resolved.ScopeRel, fe.dir()) {
		return nil
	}
	fe.depth = depth
	fe.start = rootEntry.start
	if front.ResumeAfter != "" {
		return r.visitResume(fe, catRel, front.ResumeAfter)
	}
	return r.visit(fe)
}

// visitResume walks e in ordinary pre-order, skipping entries <= resumeAfter
// while descending into ancestors of resumeAfter so mid-iteration invalidation
// never duplicates already-emitted output or re-walks consumed frontiers.
func (r *findRun) visitResume(e entry, catRel, resumeAfter string) error {
	if err := r.inv.ctx.Err(); err != nil {
		return err
	}
	eRel := normalizeCatalogRel(e.bound.Resolved.ScopeRel)
	if sourcecatalog.CompareTraversalOrder(eRel, resumeAfter) > 0 {
		return r.visit(e)
	}
	if e.dir() || e.link {
		var err error
		e, err = r.walker.inspect(e)
		if err != nil {
			if _, ok := ordinary(err); ok {
				return nil
			}
			return err
		}
	}
	descend := e.dir() && !e.link && (r.maxDepth < 0 || e.depth < r.maxDepth) && (eRel == catRel || isDescendantRel(resumeAfter, eRel))
	if !descend {
		return nil
	}
	children, release, err := r.walker.children(e, r.followAll)
	defer release()
	if err != nil {
		reason, ok := ordinary(err)
		if !ok {
			return err
		}
		r.inv.fail(false, "'%s': %s", e.display, reason)
		return nil
	}
	for _, child := range children {
		if err := r.visitResume(child, catRel, resumeAfter); err != nil {
			return err
		}
	}
	return nil
}
