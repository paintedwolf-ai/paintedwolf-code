package search

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
)

// errRetryOrdinary signals that coverage was invalidated before any output or
// frontier side effect occurred, so the caller should run ordinary traversal.
var errRetryOrdinary = errors.New("retry ordinary traversal")

// errBudgetResume signals that a live frontier consumed enough traversal_visits
// that remaining indexed entries will cross the traversal limit, so the caller
// should resume ordinary traversal from the completed frontier cursor.
var errBudgetResume = errors.New("resume ordinary traversal for traversal budget")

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
func appendRootVCSFrontier(frontiers []sourcecatalog.LiveFrontierScope, catPath, catRel string) []sourcecatalog.LiveFrontierScope {
	gitRel := joinCatalogRel(catRel, ".git")
	for _, f := range frontiers {
		if f.Path == gitRel || isDescendantRel(gitRel, f.Path) {
			return frontiers
		}
	}
	gitAbs := filepath.Join(catPath, filepath.FromSlash(gitRel))
	// The live walk of an entry that cannot be inspected reports why.
	if _, err := os.Lstat(gitAbs); errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return frontiers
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
	return out
}

// isRecoveryExcluded mirrors BoundDir.VisibleChild for a root-relative path.
func isRecoveryExcluded(rootPath, rel string) bool {
	if !strings.Contains(rel, settingsoverlay.DirName()) {
		return false
	}
	abs := filepath.Join(rootPath, filepath.FromSlash(rel))
	return settingsoverlay.HasRecoverySegment(abs) || settingsoverlay.IsRecoveryOnlyDir(abs)
}

// traversalCursor marks how far an indexed traversal progressed before resuming
// live. When subtreeDone is false, only path's own entry was visited and its
// descendants still need to be walked; when subtreeDone is true, path and its
// entire subtree were already visited.
type traversalCursor struct {
	path        string
	subtreeDone bool
}

func (c traversalCursor) empty() bool {
	return c.path == ""
}

func (c traversalCursor) alreadyVisited(rel string) bool {
	if c.path == "" {
		return false
	}
	cmp := sourcecatalog.CompareTraversalOrder(rel, c.path)
	if cmp <= 0 {
		return true
	}
	return c.subtreeDone && isDescendantRel(rel, c.path)
}

func (c traversalCursor) shouldDescend(rel string) bool {
	if c.path == "" {
		return true
	}
	if rel == c.path {
		return !c.subtreeDone
	}
	return isDescendantRel(c.path, rel)
}

func maxTraversalCursor(a, b traversalCursor) traversalCursor {
	if a.empty() {
		return b
	}
	if b.empty() {
		return a
	}
	if a.path == b.path {
		return traversalCursor{path: a.path, subtreeDone: a.subtreeDone || b.subtreeDone}
	}
	if a.subtreeDone && isDescendantRel(b.path, a.path) {
		return a
	}
	if b.subtreeDone && isDescendantRel(a.path, b.path) {
		return b
	}
	if sourcecatalog.CompareTraversalOrder(a.path, b.path) >= 0 {
		return a
	}
	return b
}

type plannedFrontier struct {
	scope  sourcecatalog.LiveFrontierScope
	resume traversalCursor
}

// mergeCandidatesAndFrontiers streams pages from it and merges disjoint live
// frontier scopes in exact component-wise traversal order. When NextPage
// reports ErrCoverageInvalidated, it returns errRetryOrdinary if nothing has
// been emitted or walked yet, or adopts the full updated Frontier() with a
// monotonic traversalCursor so already-emitted output and already-consumed
// frontiers are never repeated while unvisited children of a printed directory
// are still descended.
func mergeCandidatesAndFrontiers(
	it *sourcecatalog.PathCandidateIterator,
	w *walker,
	catRel string,
	initialFrontiers []sourcecatalog.LiveFrontierScope,
	started *bool,
	highWater *traversalCursor,
	onCandidate func(sourcecatalog.PathCandidate) error,
	onFrontier func(plannedFrontier) error,
) (resumed bool, err error) {
	frontiers := make([]plannedFrontier, len(initialFrontiers))
	for i, f := range initialFrontiers {
		frontiers[i] = plannedFrontier{scope: f, resume: traversalCursor{path: f.ResumeAfter}}
	}
	fIdx := 0
	var page []sourcecatalog.PathCandidate
	pIdx := 0
	pageNum := 0
	eof := false

	adoptInvalidatedFrontiers := func() {
		cursor := maxTraversalCursor(*highWater, traversalCursor{path: it.LastEmittedPath()})
		latest := it.Frontier()
		remaining := make([]plannedFrontier, 0, len(latest))
		for _, f := range latest {
			effResume := maxTraversalCursor(traversalCursor{path: f.ResumeAfter}, cursor)
			if effResume.alreadyVisited(f.Path) &&
				f.Path != catRel &&
				!effResume.shouldDescend(f.Path) {
				continue
			}
			f.ResumeAfter = effResume.path
			remaining = append(remaining, plannedFrontier{scope: f, resume: effResume})
		}
		slices.SortFunc(remaining, func(a, b plannedFrontier) int {
			if cmp := sourcecatalog.CompareTraversalOrder(a.scope.Path, b.scope.Path); cmp != 0 {
				return cmp
			}
			return strings.Compare(string(a.scope.Reason), string(b.scope.Reason))
		})
		frontiers = append(frontiers[:fIdx], remaining...)
	}

	coveredByFrontier := func(candPath string) bool {
		if fIdx > 0 {
			prev := frontiers[fIdx-1].scope
			if candPath == prev.Path || isDescendantRel(candPath, prev.Path) {
				return true
			}
		}
		if fIdx < len(frontiers) {
			cur := frontiers[fIdx].scope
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
			if !hasFront || sourcecatalog.CompareTraversalOrder(cand.Path, frontiers[fIdx].scope.Path) < 0 {
				pIdx++
				*highWater = maxTraversalCursor(*highWater, traversalCursor{path: cand.Path})
				if err := onCandidate(cand); err != nil {
					return resumed, err
				}
				continue
			}
		}
		front := frontiers[fIdx]
		fIdx++
		*started = true
		if front.resume.empty() {
			*highWater = maxTraversalCursor(*highWater, traversalCursor{path: front.scope.Path, subtreeDone: true})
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

func analyzeGlob(pat string, filenames bool) globAnalysis {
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
		case '*':
			hasMeta = true
			flush()
			prefixDone = true
			if filenames && i+1 < len(pat) && pat[i+1] == '*' {
				singleBefore := i == 0 || pat[i-1] == '/'
				singleAfter := i+2 == len(pat) || pat[i+2] == '/'
				if singleBefore && singleAfter {
					i += 2
					// In mvdan-sh/pattern Filenames mode, **/ compiles to
					// (.* /)? so the trailing slash is optional and must not
					// be attached to the following literal.
					if i < len(pat) && pat[i] == '/' {
						i++
					}
					continue
				}
			}
			i++
		case '?':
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
	first := analyzeGlob(patterns[0], false)
	if len(first.literals) == 0 {
		return ""
	}
	if len(patterns) == 1 {
		return first.longestLiteral
	}
	allLits := make([][]string, len(patterns))
	allLits[0] = first.literals
	for i := 1; i < len(patterns); i++ {
		a := analyzeGlob(patterns[i], false)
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

// catalogPathPrefix returns the prefix prepended to relUnderRoot(catRel, p)
// in catalog root-relative paths.
func catalogPathPrefix(catRel string) string {
	if catRel == "" || catRel == "." {
		return ""
	}
	return catRel + "/"
}

// displayPrefix returns the prefix joinDisplay(dirDisplay, sub) prepends to
// every non-empty descendant sub under dirDisplay.
func displayPrefix(dirDisplay string) string {
	if dirDisplay == "" {
		return ""
	}
	if strings.HasSuffix(dirDisplay, "/") {
		return dirDisplay
	}
	return dirDisplay + "/"
}

// displayPathNecessaryLiteral derives a literal substring that must appear in
// the catalog root-relative path cand.Path = catPrefix + sub whenever pat
// matches subject = dispPrefix + sub. Any literal that could match wholly or
// partially inside a display-only prefix not shared with catPrefix is trimmed
// or dropped so no real match is ever omitted.
func displayPathNecessaryLiteral(pat, dispPrefix, catPrefix string, filenames, caseSensitive bool) string {
	if pat == "" {
		return ""
	}
	if strings.HasSuffix(catPrefix, dispPrefix) {
		return analyzeGlob(pat, filenames).longestLiteral
	}
	if !caseSensitive && !isASCIIPlanString(dispPrefix) {
		return ""
	}
	if dispPrefix != "" && !strings.ContainsAny(dispPrefix, "*?[\\") && len(pat) >= len(dispPrefix) {
		head := pat[:len(dispPrefix)]
		matched := head == dispPrefix
		if !matched && !caseSensitive && isASCIIPlanString(head) {
			matched = strings.EqualFold(head, dispPrefix)
		}
		if matched {
			return analyzeGlob(pat[len(dispPrefix):], filenames).longestLiteral
		}
	}
	a := analyzeGlob(pat, filenames)
	best := ""
	for _, lit := range a.literals {
		safe := trimDisplayPrefixOverlap(lit, dispPrefix, caseSensitive)
		if len(safe) > len(best) {
			best = safe
		}
	}
	return best
}

func trimDisplayPrefixOverlap(lit, dispPrefix string, caseSensitive bool) string {
	if lit == "" || dispPrefix == "" {
		return lit
	}
	cmpLit, cmpDisp := lit, dispPrefix
	if !caseSensitive {
		if !isASCIIPlanString(lit) || !isASCIIPlanString(dispPrefix) {
			return ""
		}
		cmpLit = strings.ToLower(lit)
		cmpDisp = strings.ToLower(dispPrefix)
	}
	if strings.Contains(cmpDisp, cmpLit) {
		return ""
	}
	maxK := min(len(cmpLit)-1, len(cmpDisp))
	for k := maxK; k >= 1; k-- {
		if strings.HasSuffix(cmpDisp, cmpLit[:k]) {
			return lit[k:]
		}
	}
	return lit
}

func isASCIIPlanString(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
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
