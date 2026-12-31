package search

import (
	"errors"
	"io/fs"
	"strings"

	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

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
		SubtreePrefix:               catRel,
		MinDepth:                    baseDepth + max(1, minDepth),
		BasenameExactCaseSensitive:  true,
		BasenamePrefixCaseSensitive: true,
		LiteralsCaseSensitive:       true,
		PageSize:                    pageSize,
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
		a := analyzeGlob(pred.pattern, false)
		switch {
		case a.exact != "" && q.BasenameExact == "":
			q.BasenameExact = a.exact
			q.BasenameExactCaseSensitive = pred.caseSensitive
		case a.prefix != "" && q.BasenamePrefix == "" && q.BasenameExact == "":
			q.BasenamePrefix = a.prefix
			q.BasenamePrefixCaseSensitive = pred.caseSensitive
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
	dispPref := displayPrefix(display)
	catPref := catalogPathPrefix(catRel)
	for _, pred := range p.pathPreds {
		if lit := displayPathNecessaryLiteral(pred.pattern, dispPref, catPref, false, pred.caseSensitive); lit != "" {
			q.RequiredLiterals = append(q.RequiredLiterals, lit)
			if !pred.caseSensitive {
				q.LiteralsCaseSensitive = false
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

	filter, err := r.walker.filter(rootEntry.bound)
	if err != nil {
		return true, err
	}
	frontiers := appendRootVCSFrontier(it.Frontier(), catPath, catRel)
	if r.walker.maximum > 0 {
		if r.walker.wouldExceedLogical(logicalCount) {
			return false, nil
		}
		if r.multiOperand && (len(frontiers) > 0 || r.walker.hasRestrictedReadGlobs()) {
			return false, nil
		}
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

	ancestorsAllowed := newFindAncestorChecker(catPath, catRel, filter)

	started := r.inv.out.written > outBefore
	highWater := traversalCursor{}
	if started {
		highWater = traversalCursor{path: catRel}
	}
	var chargedIndexed int64
	lastCharged := catRel
	var budgetResumeAfter traversalCursor

	onCandidate := func(cand sourcecatalog.PathCandidate) error {
		return r.evalIndexedFindCandidate(rootEntry, plan, catPath, catRel, filter, ancestorsAllowed, cand, &started)
	}
	onFrontier := func(front plannedFrontier) error {
		if front.resume.empty() {
			delta, err := it.SubtreeEntryCountBetween(r.inv.ctx, lastCharged, front.scope.Path)
			if err != nil {
				return err
			}
			if delta > 0 {
				if err := r.walker.chargeLogical(delta); err != nil {
					return err
				}
				chargedIndexed += delta
			}
			lastCharged = front.scope.Path
		}
		if err := r.visitIndexedFindFrontier(it, rootEntry, catPath, catRel, filter, ancestorsAllowed, front); err != nil {
			return err
		}
		if front.resume.empty() && r.walker.maximum > 0 {
			if remaining := logicalCount - chargedIndexed; r.walker.wouldExceedLogical(remaining) {
				budgetResumeAfter = traversalCursor{path: front.scope.Path, subtreeDone: true}
				return errBudgetResume
			}
		}
		return nil
	}

	resumed, err := mergeCandidatesAndFrontiers(it, r.walker, catRel, frontiers, &started, &highWater, onCandidate, onFrontier)
	if errors.Is(err, errRetryOrdinary) {
		return false, nil
	}
	if errors.Is(err, errBudgetResume) {
		r.walker.resumeSiblingsCharged = true
		resumeErr := r.visitResume(rootEntry, catRel, budgetResumeAfter)
		r.walker.resumeSiblingsCharged = false
		return true, resumeErr
	}
	if err != nil {
		return true, err
	}
	if !resumed {
		if remaining := logicalCount - chargedIndexed; remaining > 0 {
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
			if _, ok := projectpaths.UtilityFailure(r.inv.tc.Effects.Out, display, bindErr); ok {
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
	front plannedFrontier,
) error {
	if front.scope.Path == catRel && !front.resume.empty() {
		it.RecordFrontierVisit(1)
		return r.visitResume(rootEntry, catRel, front.resume)
	}
	depth := relDepth(catRel, front.scope.Path)
	if r.maxDepth >= 0 && depth > r.maxDepth {
		return nil
	}
	if isRecoveryExcluded(catPath, front.scope.Path) || !ancestorsAllowed(front.scope.Path) {
		return nil
	}
	if !entryMayBeRead(filter, front.scope.Path) {
		return nil
	}
	frontDisp := joinDisplay(rootEntry.display, relUnderRoot(catRel, front.scope.Path))
	it.RecordFrontierVisit(1)
	fe, err := r.walker.operand(frontDisp, false)
	if err != nil {
		if _, ok := projectpaths.UtilityFailure(r.inv.tc.Effects.Out, frontDisp, err); ok {
			return nil
		}
		return err
	}
	if filter != nil && !filter(fe.bound.Resolved.ScopeRel, fe.dir()) {
		return nil
	}
	fe.depth = depth
	fe.start = rootEntry.start
	if !front.resume.empty() {
		return r.visitResume(fe, catRel, front.resume)
	}
	return r.visit(fe)
}

// visitResume walks e in ordinary pre-order, skipping entries already visited
// by resumeAfter while descending into directories whose children remain
// unvisited (ancestors of resumeAfter, or resumeAfter itself when only its own
// entry was done).
func (r *findRun) visitResume(e entry, catRel string, resumeAfter traversalCursor) error {
	if err := r.inv.ctx.Err(); err != nil {
		return err
	}
	eRel := normalizeCatalogRel(e.bound.Resolved.ScopeRel)
	if !resumeAfter.alreadyVisited(eRel) {
		return r.visit(e)
	}
	if e.dir() || e.link {
		var err error
		e, err = r.walker.inspect(e)
		if err != nil {
			if _, ok := projectpaths.UtilityFailure(r.inv.tc.Effects.Out, e.display, err); ok {
				return nil
			}
			return err
		}
	}
	descend := e.dir() && !e.link && (r.maxDepth < 0 || e.depth < r.maxDepth) && (eRel == catRel || resumeAfter.shouldDescend(eRel))
	if !descend {
		return nil
	}
	prevResume := r.walker.resumeAfter
	r.walker.resumeAfter = resumeAfter
	children, release, err := r.walker.children(e, r.followAll)
	r.walker.resumeAfter = prevResume
	defer release()
	if err != nil {
		reason, ok := projectpaths.UtilityFailure(r.inv.tc.Effects.Out, e.display, err)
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
