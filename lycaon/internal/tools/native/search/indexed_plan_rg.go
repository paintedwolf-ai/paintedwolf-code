package search

import (
	"errors"
	"io/fs"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// rgCandidatePlanSpec holds the explicit pure inputs required to build a
// catalog PathCandidateQuery for an rg --files operand.
type rgCandidatePlanSpec struct {
	dirDisplay string
	catRel     string
	hidden     bool
	follow     bool
	globs      []rgGlob
	typeNames  []string
	pageSize   int
}

func buildRgCandidateQuery(spec rgCandidatePlanSpec) sourcecatalog.PathCandidateQuery {
	q := sourcecatalog.PathCandidateQuery{
		Scope: sourcecatalog.FileScope{
			Audience:      sourcecatalog.HumanAudience,
			IncludeHidden: spec.hidden || pathHasHiddenSegment(spec.catRel),
		},
		SubtreePrefix:               spec.catRel,
		Kinds:                       []sourcecatalog.EntryKind{sourcecatalog.EntryKindRegular},
		FollowSymlinks:              spec.follow,
		BasenameExactCaseSensitive:  true,
		BasenamePrefixCaseSensitive: true,
		LiteralsCaseSensitive:       true,
		PageSize:                    spec.pageSize,
	}

	var posGlobs []rgGlob
	for _, g := range spec.globs {
		if !g.exclude {
			posGlobs = append(posGlobs, g)
		}
	}
	if len(posGlobs) == 1 {
		g := posGlobs[0]
		if !g.anchored {
			a := analyzeGlob(g.raw, false)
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
		} else {
			rgDispPref := strings.TrimPrefix(displayPrefix(spec.dirDisplay), "./")
			catPref := catalogPathPrefix(spec.catRel)
			if lit := displayPathNecessaryLiteral(g.raw, rgDispPref, catPref, true, true); lit != "" {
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

	if len(spec.typeNames) > 0 {
		var globs []string
		for _, name := range spec.typeNames {
			globs = append(globs, rgTypes[name]...)
		}
		if lit := commonGlobLiteral(globs); lit != "" {
			q.RequiredLiterals = append(q.RequiredLiterals, lit)
		}
	}

	return q
}

// indexedRgTraversal executes indexed rg --files traversal for one directory
// operand by merging catalog path candidates with disjoint live frontiers,
// enforcing read authority, quotas, and duplicate-free mid-iteration resume.
type indexedRgTraversal struct {
	inv          *invocation
	walker       *walker
	selection    *selection
	follow       bool
	quietErrors  bool
	multiOperand bool
	typeNames    []string
	nameEnd      string
	stopped      func() bool
	walkDir      func(dir entry, ancestors map[[2]uint64]bool) error
	visitFile    func(file entry) error
}

func (r *grepRun) newIndexedRgTraversal() *indexedRgTraversal {
	return &indexedRgTraversal{
		inv:          r.inv,
		walker:       r.walker,
		selection:    &r.selection,
		follow:       r.follow,
		quietErrors:  r.quietErrors,
		multiOperand: len(r.operands) > 1,
		typeNames:    r.inv.values("-t"),
		nameEnd:      r.nameEnd("\n"),
		stopped:      func() bool { return r.stopped },
		walkDir:      r.walk,
		visitFile:    func(file entry) error { return r.searchFile(file, r.forcedNames(true), true) },
	}
}

// run executes indexed rg --files for one directory operand using the catalog
// candidate iterator merged with disjoint live frontiers. Returns (false, nil)
// when the operand should fall back to the ordinary walker.
func (t *indexedRgTraversal) run(dir entry) (bool, error) {
	catID, catPath, catRel, ok := resolveCatalogScope(t.walker, dir)
	if !ok {
		return false, nil
	}
	query := buildRgCandidateQuery(rgCandidatePlanSpec{
		dirDisplay: dir.display,
		catRel:     catRel,
		hidden:     t.selection.hidden,
		follow:     t.follow,
		globs:      t.selection.globs,
		typeNames:  t.typeNames,
		pageSize:   t.inv.owners.indexedPageSize,
	})
	it, status, err := t.inv.owners.Catalog.Trees.OpenPathCandidates(
		t.inv.ctx,
		t.inv.tc.Identity.ProjectID,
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

	logicalCount, measured, err := it.SubtreeEntryCount(t.inv.ctx)
	if err != nil {
		return false, err
	}
	if !measured {
		return false, nil
	}

	filter, err := t.walker.filter(dir.bound)
	if err != nil {
		return true, err
	}
	frontiers := it.Frontier()
	if t.selection.hidden {
		frontiers = appendRootVCSFrontier(frontiers, catPath, catRel)
	}

	if t.walker.maximum > 0 {
		if t.walker.wouldExceedLogical(logicalCount) {
			return false, nil
		}
		// For multi-operand rg --files, when pruning (ignore/hidden/dir-globs/
		// read-filter) or live frontiers make logicalCount inexact for this
		// operand, later operands may span a different/larger root, an external
		// authorized directory, or unindexed live-only subtrees whose visits
		// cannot be bounded from this iterator. Use ordinary traversal so exact
		// limit crossings, output prefixes, statuses, and diagnostics match.
		hasNegGlob := slices.ContainsFunc(t.selection.globs, func(g rgGlob) bool { return g.exclude })
		hasPruning := !t.selection.hidden || (t.selection.unrestricted == 0 && !t.selection.noIgnore) ||
			len(t.selection.excludeDirs) > 0 || len(t.selection.includeDirs) > 0 || hasNegGlob || filter != nil
		if t.multiOperand && (hasPruning || len(frontiers) > 0) {
			return false, nil
		}
	}

	admitter := newIndexedRgCandidateAdmitter(t.inv, t.walker, t.selection, dir, catPath, catRel, filter)

	started := false
	highWater := traversalCursor{}
	var chargedIndexed int64
	lastCharged := catRel
	var budgetResumeAfter traversalCursor

	onCandidate := func(cand sourcecatalog.PathCandidate) error {
		return t.evalCandidate(admitter, cand, &started)
	}
	onFrontier := func(front plannedFrontier) error {
		if front.resume.empty() {
			delta, err := it.SubtreeEntryCountBetween(t.inv.ctx, lastCharged, front.scope.Path)
			if err != nil {
				return err
			}
			if delta > 0 {
				if err := t.walker.chargeLogical(delta); err != nil {
					return err
				}
				chargedIndexed += delta
			}
			lastCharged = front.scope.Path
		}
		if err := t.visitFrontier(it, dir, catPath, catRel, filter, admitter.admitAncestors, front); err != nil {
			return err
		}
		if front.resume.empty() && t.walker.maximum > 0 {
			if remaining := logicalCount - chargedIndexed; t.walker.wouldExceedLogical(remaining) {
				budgetResumeAfter = traversalCursor{path: front.scope.Path, subtreeDone: true}
				return errBudgetResume
			}
		}
		return nil
	}

	resumed, err := mergeCandidatesAndFrontiers(it, t.walker, catRel, frontiers, &started, &highWater, onCandidate, onFrontier)
	if errors.Is(err, errRetryOrdinary) {
		return false, nil
	}
	if errors.Is(err, errBudgetResume) {
		t.walker.resumeSiblingsCharged = true
		resumeErr := t.walkResume(dir, map[[2]uint64]bool{}, budgetResumeAfter)
		t.walker.resumeSiblingsCharged = false
		return true, resumeErr
	}
	if err != nil {
		return true, err
	}
	if !resumed {
		if remaining := logicalCount - chargedIndexed; remaining > 0 {
			if err := t.walker.chargeLogical(remaining); err != nil {
				return true, err
			}
		}
	}
	t.walker.work.indexedPlans++
	stats := it.Stats()
	t.walker.work.indexedRows += stats.QueryRowsExamined
	t.walker.work.indexedCandidates += stats.QueryRowsReturned
	t.walker.work.indexedFrontiers += stats.FrontierScopes
	return true, nil
}

// indexedRgCandidateAdmitter is the single rg candidate admission authority
// shared by indexed rg --files traversal and typed rg --files | fzf pipelines.
// Every candidate is verified and admitted through the selection owner without
// a separate hand-maintained selector bypass list.
type indexedRgCandidateAdmitter struct {
	inv       *invocation
	walker    *walker
	selection *selection
	dir       entry
	catPath   string
	catRel    string
	filter    func(string, bool) bool
	dirAdmit  map[string]bool
}

func newIndexedRgCandidateAdmitter(
	inv *invocation,
	walker *walker,
	selection *selection,
	dir entry,
	catPath, catRel string,
	filter func(string, bool) bool,
) *indexedRgCandidateAdmitter {
	return &indexedRgCandidateAdmitter{
		inv:       inv,
		walker:    walker,
		selection: selection,
		dir:       dir,
		catPath:   catPath,
		catRel:    catRel,
		filter:    filter,
		dirAdmit:  map[string]bool{},
	}
}

func (a *indexedRgCandidateAdmitter) admitAncestors(targetRel string) (bool, error) {
	sub := relUnderRoot(a.catRel, targetRel)
	if sub == "" {
		return true, nil
	}
	parts := strings.Split(sub, "/")
	if len(parts) <= 1 {
		return true, nil
	}
	curRel := a.catRel
	curDisp := a.dir.display
	for _, seg := range parts[:len(parts)-1] {
		curRel = joinCatalogRel(curRel, seg)
		curDisp = joinDisplay(curDisp, seg)
		if cached, seen := a.dirAdmit[curRel]; seen {
			if !cached {
				return false, nil
			}
			continue
		}
		if isRecoveryExcluded(a.catPath, curRel) || (a.filter != nil && !a.filter(curRel, true)) {
			a.dirAdmit[curRel] = false
			return false, nil
		}
		ancEntry := syntheticEntry(a.dir, curRel, curDisp, seg, fs.ModeDir|0o755, false)
		admitted, err := a.selection.admit(ancEntry)
		if err != nil {
			return false, err
		}
		a.dirAdmit[curRel] = admitted
		if !admitted {
			return false, nil
		}
	}
	return true, nil
}

// admitCandidate validates one catalog candidate through ancestor admission,
// read-filter checks, live BindEntry regular-file verification for unknown-kind
// rows (accounting metadata reads on walker.work), and selection.admit.
func (a *indexedRgCandidateAdmitter) admitCandidate(
	cand sourcecatalog.PathCandidate,
	beforeResolve func(),
	onLiveBindErr func(error) (skip bool, decline string, err error),
) (entry, bool, string, error) {
	if cand.Path == a.catRel || (cand.Kind != sourcecatalog.EntryKindRegular && cand.Kind != sourcecatalog.EntryKindUnknown) {
		return entry{}, false, "", nil
	}
	if (cand.AgentMetadata || strings.Contains(cand.Path, settingsoverlay.DirName())) && isRecoveryExcluded(a.catPath, cand.Path) {
		return entry{}, false, "", nil
	}
	sub := relUnderRoot(a.catRel, cand.Path)
	if sub == "" {
		return entry{}, false, "", nil
	}
	ancOK, err := a.admitAncestors(cand.Path)
	if err != nil {
		return entry{}, false, "ancestor_admit_error", err
	}
	if !ancOK {
		return entry{}, false, "", nil
	}
	if cand.Kind == sourcecatalog.EntryKindRegular {
		if a.filter != nil && !a.filter(cand.Path, false) {
			return entry{}, false, "", nil
		}
	} else if !entryMayBeRead(a.filter, cand.Path) {
		return entry{}, false, "", nil
	}
	if beforeResolve != nil {
		beforeResolve()
	}
	display := joinDisplay(a.dir.display, sub)
	var ce entry
	if cand.Kind == sourcecatalog.EntryKindRegular {
		ce = syntheticEntry(a.dir, cand.Path, display, cand.Name, 0o644, false)
	} else {
		bound, st, bindErr := a.inv.paths.BindEntry(a.inv.ctx, display)
		a.walker.work.metadata++
		if bindErr != nil {
			skip, decline, err := onLiveBindErr(bindErr)
			if skip {
				return entry{}, false, "", nil
			}
			return entry{}, false, decline, err
		}
		if !st.Mode.IsRegular() || st.Mode&fs.ModeSymlink != 0 {
			return entry{}, false, "", nil
		}
		if a.filter != nil && !a.filter(bound.Resolved.ScopeRel, false) {
			return entry{}, false, "", nil
		}
		ce = entry{display: display, name: cand.Name, bound: bound, stat: st, depth: relDepth(a.catRel, cand.Path), start: a.dir.start}
	}
	admitted, err := a.selection.admit(ce)
	if err != nil {
		return entry{}, false, "entry_admit_error", err
	}
	if !admitted {
		return entry{}, false, "", nil
	}
	return ce, true, "", nil
}

func (t *indexedRgTraversal) evalCandidate(
	admitter *indexedRgCandidateAdmitter,
	cand sourcecatalog.PathCandidate,
	started *bool,
) error {
	if t.stopped() {
		return nil
	}
	ce, admitted, _, err := admitter.admitCandidate(
		cand,
		t.walker.visitPhysical,
		func(bindErr error) (bool, string, error) {
			if _, ok := projectpaths.UtilityFailure(t.inv.tc.Effects.Out, cand.Path, bindErr); ok {
				return true, "", nil
			}
			return false, "", bindErr
		},
	)
	if err != nil || !admitted {
		return err
	}
	if _, err := t.inv.out.w.Write(nil); err != nil {
		return err
	}
	*started = true
	return t.inv.out.text(ce.display, t.nameEnd)
}

func (t *indexedRgTraversal) visitFrontier(
	it *sourcecatalog.PathCandidateIterator,
	dir entry,
	catPath, catRel string,
	filter func(string, bool) bool,
	admitAncestors func(string) (bool, error),
	front plannedFrontier,
) error {
	if t.stopped() {
		return nil
	}
	if front.scope.Path == catRel && !front.resume.empty() {
		it.RecordFrontierVisit(1)
		return t.walkResume(dir, map[[2]uint64]bool{}, front.resume)
	}
	if isRecoveryExcluded(catPath, front.scope.Path) {
		return nil
	}
	ancOK, err := admitAncestors(front.scope.Path)
	if err != nil || !ancOK {
		return err
	}
	if !entryMayBeRead(filter, front.scope.Path) {
		return nil
	}
	frontDisp := joinDisplay(dir.display, relUnderRoot(catRel, front.scope.Path))
	it.RecordFrontierVisit(1)
	fe, err := t.walker.operand(frontDisp, t.follow)
	if err != nil {
		if _, ok := projectpaths.UtilityFailure(t.inv.tc.Effects.Out, frontDisp, err); ok {
			return nil
		}
		return err
	}
	if fe.link && !t.follow {
		return nil
	}
	if filter != nil && !filter(fe.bound.Resolved.ScopeRel, fe.dir()) {
		return nil
	}
	admitted, err := t.selection.admit(fe)
	if err != nil || !admitted {
		return err
	}
	switch {
	case fe.dir():
		ancestors := t.frontierAncestors(dir, catRel, front.scope.Path)
		if !front.resume.empty() {
			return t.walkResume(fe, ancestors, front.resume)
		}
		return t.walkDir(fe, ancestors)
	case fe.file():
		if front.resume.alreadyVisited(front.scope.Path) {
			return nil
		}
		return t.visitFile(fe)
	}
	return nil
}

// walkResume walks dir in ordinary byte order, skipping entries already visited
// by resumeAfter while descending into directories whose children remain
// unvisited so mid-iteration invalidation never duplicates already-emitted
// output or re-walks consumed frontiers.
func (t *indexedRgTraversal) walkResume(dir entry, ancestors map[[2]uint64]bool, resumeAfter traversalCursor) error {
	inv := t.inv
	if id, ok := identity(dir.stat); ok {
		if ancestors[id] {
			inv.warn(t.quietErrors, "%s: warning: recursive directory loop", displayOr(dir.display))
			return nil
		}
		ancestors[id] = true
		defer delete(ancestors, id)
	}
	prevResume := t.walker.resumeAfter
	t.walker.resumeAfter = resumeAfter
	children, release, err := t.walker.children(dir, t.follow)
	t.walker.resumeAfter = prevResume
	defer release()
	if err != nil {
		if reason, ok := projectpaths.UtilityFailure(t.inv.tc.Effects.Out, displayOr(dir.display), err); ok {
			inv.fail(t.quietErrors, "%s: %s", displayOr(dir.display), reason)
			return nil
		}
		return err
	}
	for _, child := range children {
		if t.stopped() {
			return nil
		}
		if _, err := t.inv.out.w.Write(nil); err != nil {
			return err
		}
		if child.link && !t.follow {
			continue
		}
		childRel := normalizeCatalogRel(child.bound.Resolved.ScopeRel)
		if resumeAfter.alreadyVisited(childRel) {
			if child.dir() && resumeAfter.shouldDescend(childRel) {
				admitted, err := t.selection.admit(child)
				if err != nil {
					return err
				}
				if admitted {
					if err := t.walkResume(child, ancestors, resumeAfter); err != nil {
						return err
					}
				}
			}
			continue
		}
		admitted, err := t.selection.admit(child)
		if err != nil {
			return err
		}
		if !admitted {
			continue
		}
		switch {
		case child.dir():
			if err := t.walkDir(child, ancestors); err != nil {
				return err
			}
		case child.file():
			if err := t.visitFile(child); err != nil {
				return err
			}
		}
	}
	return nil
}

func (t *indexedRgTraversal) frontierAncestors(dir entry, catRel, frontRel string) map[[2]uint64]bool {
	ancestors := map[[2]uint64]bool{}
	if id, ok := identity(dir.stat); ok {
		ancestors[id] = true
	}
	if !t.follow {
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
		if b, err := t.inv.paths.Bind(t.inv.ctx, curDisp, false); err == nil && !b.Null {
			if st, err := b.Stat(true); err == nil {
				if id, ok := identity(st); ok {
					ancestors[id] = true
				}
			}
		}
	}
	return ancestors
}
