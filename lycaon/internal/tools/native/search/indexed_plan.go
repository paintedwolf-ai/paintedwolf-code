package search

import (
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

// resolveCatalogScope checks whether dir is eligible for indexed candidate
// traversal under the current PlanMode, watcher coverage, and traversal budget.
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
	if w.maximum > 0 {
		rootFiles, err := catalog.Trees.RootFileCount(
			w.inv.ctx,
			w.inv.tc.Identity.ProjectID,
			sourcecatalog.Root{ID: catID, Path: catPath},
			sourcecatalog.FileScope{Audience: sourcecatalog.HumanAudience, IncludeHidden: true},
			0,
		)
		if err != nil || w.visited+int64(rootFiles.Count) >= w.maximum || (!rootFiles.Measured && w.maximum < 1000) {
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
	if _, err := os.Lstat(gitAbs); err != nil {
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

// mergeCandidatesAndFrontiers streams pages from it and merges disjoint live
// frontier scopes in exact component-wise traversal order.
func mergeCandidatesAndFrontiers(
	it *sourcecatalog.PathCandidateIterator,
	w *walker,
	initialFrontiers []sourcecatalog.LiveFrontierScope,
	onCandidate func(sourcecatalog.PathCandidate) error,
	onFrontier func(sourcecatalog.LiveFrontierScope) error,
) error {
	frontiers := slices.Clone(initialFrontiers)
	knownFrontierCount := len(it.Frontier())
	fIdx := 0
	var page []sourcecatalog.PathCandidate
	pIdx := 0
	eof := false
	lastEmitted := ""

	adoptDynamicFrontiers := func() {
		latest := it.Frontier()
		if len(latest) <= knownFrontierCount {
			return
		}
		knownFrontierCount = len(latest)
		for _, f := range latest {
			if lastEmitted != "" && sourcecatalog.CompareTraversalOrder(f.Path, lastEmitted) <= 0 {
				continue
			}
			covered := false
			for _, existing := range frontiers {
				if existing.Path == f.Path || isDescendantRel(f.Path, existing.Path) {
					covered = true
					break
				}
			}
			if !covered {
				frontiers = append(frontiers, f)
			}
		}
		if fIdx < len(frontiers) {
			slices.SortFunc(frontiers[fIdx:], func(a, b sourcecatalog.LiveFrontierScope) int {
				if cmp := sourcecatalog.CompareTraversalOrder(a.Path, b.Path); cmp != 0 {
					return cmp
				}
				return strings.Compare(string(a.Reason), string(b.Reason))
			})
		}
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
			return err
		}
		if pIdx >= len(page) && !eof {
			next, err := it.NextPage(w.inv.ctx)
			if err != nil {
				return err
			}
			adoptDynamicFrontiers()
			if len(next) == 0 {
				eof = true
				page = nil
			} else {
				page = next
				pIdx = 0
			}
		}
		hasCand := pIdx < len(page)
		hasFront := fIdx < len(frontiers)
		if !hasCand && !hasFront {
			return nil
		}
		if hasCand {
			cand := page[pIdx]
			if coveredByFrontier(cand.Path) {
				pIdx++
				continue
			}
			if !hasFront || sourcecatalog.CompareTraversalOrder(cand.Path, frontiers[fIdx].Path) < 0 {
				pIdx++
				lastEmitted = cand.Path
				if err := onCandidate(cand); err != nil {
					return err
				}
				continue
			}
		}
		front := frontiers[fIdx]
		fIdx++
		lastEmitted = front.Path
		if err := onFrontier(front); err != nil {
			return err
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
	// Check candidate substrings from first.longestLiteral (or its suffix/prefix
	// chunks) against all other patterns' literal runs.
	best := ""
	for _, cand := range first.literals {
		// Try full literal and common prefixes/suffixes (e.g. ".py" in ".pyi").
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
	}

	// Narrow from positive -g globs.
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

	// Narrow from positive -t file types.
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

	filter, err := r.walker.filter(dir.bound)
	if err != nil {
		return true, err
	}
	frontiers := it.Frontier()
	if r.selection.hidden {
		frontiers = appendRootVCSFrontier(frontiers, catPath, catRel)
	}

	dirAdmit := map[string]bool{}
	admitAncestors := func(targetRel string) (bool, error) {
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
			if isRecoveryExcluded(catPath, curRel) {
				dirAdmit[curRel] = false
				return false, nil
			}
			if filter != nil && !filter(curRel, true) {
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

	onCandidate := func(cand sourcecatalog.PathCandidate) error {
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
		if err := r.walker.visit(); err != nil {
			return err
		}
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
		return r.inv.out.text(display, r.nameEnd("\n"))
	}

	onFrontier := func(front sourcecatalog.LiveFrontierScope) error {
		if r.stopped {
			return nil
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
			return r.walk(fe, ancestors)
		case fe.file():
			return r.searchFile(fe, r.forcedNames(true), true)
		}
		return nil
	}

	if err := mergeCandidatesAndFrontiers(it, r.walker, frontiers, onCandidate, onFrontier); err != nil {
		return true, err
	}
	r.walker.work.indexedPlans++
	stats := it.Stats()
	r.walker.work.indexedRows += stats.QueryRowsExamined
	r.walker.work.indexedCandidates += stats.RowsReturned
	r.walker.work.indexedFrontiers += stats.FrontierScopes
	return true, nil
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
			// Reject "or", "not", or unknown node types.
			return false
		}
	}
	if !walk(r.expr) {
		return findIndexPlan{}, false
	}
	return plan, true
}

func (p findIndexPlan) buildQuery(catRel, display string, minDepth, maxDepth int) sourcecatalog.PathCandidateQuery {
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
	query := plan.buildQuery(catRel, rootEntry.display, r.minDepth, r.maxDepth)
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

	frontiers := appendRootVCSFrontier(it.Frontier(), catPath, catRel)

	ancFilterMemo := map[string]bool{}
	ancestorsAllowed := func(targetRel string) bool {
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

	onCandidate := func(cand sourcecatalog.PathCandidate) error {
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

		var ce entry
		switch cand.Kind {
		case sourcecatalog.EntryKindRegular:
			if filter != nil && !filter(cand.Path, false) {
				return nil
			}
			if err := r.walker.visit(); err != nil {
				return err
			}
			ce = syntheticEntry(rootEntry, cand.Path, display, cand.Name, 0o644, false)
			ce.depth = depth
		case sourcecatalog.EntryKindDir:
			if filter != nil && !filter(cand.Path, true) {
				return nil
			}
			if err := r.walker.visit(); err != nil {
				return err
			}
			ce = syntheticEntry(rootEntry, cand.Path, display, cand.Name, fs.ModeDir|0o755, false)
			ce.depth = depth
		case sourcecatalog.EntryKindSymlink:
			if filter != nil && !filter(cand.Path, false) {
				return nil
			}
			if err := r.walker.visit(); err != nil {
				return err
			}
			ce = syntheticEntry(rootEntry, cand.Path, display, cand.Name, fs.ModeSymlink|0o777, true)
			ce.depth = depth
		default:
			// EntryKindUnknown or EntryKindOther: fall back to live no-follow inspection.
			if !entryMayBeRead(filter, cand.Path) {
				return nil
			}
			if err := r.walker.visit(); err != nil {
				return err
			}
			bound, st, bindErr := r.inv.paths.BindEntry(r.inv.ctx, display)
			r.walker.work.metadata++
			if bindErr != nil {
				if _, ok := ordinary(bindErr); ok {
					return nil
				}
				return bindErr
			}
			isDir := st.Mode.IsDir()
			if filter != nil && !filter(bound.Resolved.ScopeRel, isDir) {
				return nil
			}
			ce = entry{
				display: display,
				name:    cand.Name,
				bound:   bound,
				stat:    st,
				depth:   depth,
				start:   rootEntry.start,
				link:    st.Mode&fs.ModeSymlink != 0,
			}
		}

		if err := r.inv.ctx.Err(); err != nil {
			return err
		}
		if !r.actions {
			if _, err := r.inv.out.w.Write(nil); err != nil {
				return err
			}
		}
		_, err := r.expr.eval(r, ce)
		return err
	}

	onFrontier := func(front sourcecatalog.LiveFrontierScope) error {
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
		return r.visit(fe)
	}

	if err := mergeCandidatesAndFrontiers(it, r.walker, frontiers, onCandidate, onFrontier); err != nil {
		return true, err
	}
	r.walker.work.indexedPlans++
	stats := it.Stats()
	r.walker.work.indexedRows += stats.QueryRowsExamined
	r.walker.work.indexedCandidates += stats.RowsReturned
	r.walker.work.indexedFrontiers += stats.FrontierScopes
	return true, nil
}
