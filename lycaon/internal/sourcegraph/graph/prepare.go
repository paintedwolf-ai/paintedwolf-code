package graph

import (
	"context"
	"errors"
	"slices"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// prepareParsers loads one-time per-process parser state for the files this
// load will actually parse. Queries on files, cached analyses, or cached
// syntax entries load no extra parsers.
func (s *Source) prepareParsers(ctx context.Context, tables []string, want demand, prefix string) error {
	loader, ok := s.parser.(ParserLoader)
	if !ok {
		return nil
	}
	if prefix == "" && s.canProject(tables) {
		if s.compact != nil {
			return nil
		}
	} else if !s.willColdParse(want, prefix) {
		return nil
	}
	var toParse []File
	for _, f := range s.modules.known {
		if prefix != "" && !relation.MatchesPrefix(f.Path, prefix) {
			continue
		}
		if _, ok := providers[f.Lang]; !ok || f.Size > MaxFileBytes {
			continue
		}
		if s.cache.has(key{s.id.RootID, s.id.Visibility, s.version, f}) {
			continue
		}
		toParse = append(toParse, f)
	}
	if len(toParse) == 0 {
		return nil
	}
	return loader.PrepareParsers(ctx, toParse)
}

type liveAction uint8

const (
	liveKeep liveAction = iota
	liveExtend
	liveTrim
	liveDrop
)

// liveReuse decides whether the current live analysis already answers
// (want, prefix), can be extended in place, must be trimmed back to liveMark,
// or must be dropped without rollback.
func (s *Source) liveReuse(want demand, prefix string) liveAction {
	if s.live == nil || s.live.answers(want, prefix) {
		return liveKeep
	}
	switch {
	case s.trimmable():
		return liveTrim
	case s.live.prefix != prefix:
		return liveDrop
	default:
		return liveExtend
	}
}

func (s *Source) willColdParse(want demand, prefix string) bool {
	if s.live != nil && s.liveReuse(want, prefix) == liveKeep {
		return false
	}
	for _, rel := range semantic {
		if want[rel] {
			return true
		}
	}
	return false
}

// A lease pins each unit once. Later statements derive only newly requested
// rows from those units. Older exported slices are never reused as builders.
func (s *Source) analyze(ctx context.Context, want demand, prefix string) error {
	// A differently scoped analysis spends the budget differently, so
	// reusing it would make one statement's rows depend on earlier ones.
	switch s.liveReuse(want, prefix) {
	case liveKeep, liveExtend:
	case liveTrim:
		s.live = nil
		s.rollback(s.liveMark)
	case liveDrop:
		// Later state holds charges past the mark; keep them until Close.
		s.live = nil
	}
	missing := demand{}
	for _, rel := range semantic {
		if want[rel] && (s.live == nil || !s.live.request[rel]) {
			missing[rel] = true
		}
	}
	if len(missing) == 0 {
		return nil
	}
	mark := len(s.releases)
	prior := s.live
	defer func() {
		if s.live == prior {
			s.rollback(mark)
		}
	}()
	a := newAnalysis(make(rows), missing)
	a.prefix = prefix
	a.files(s.inventory, s.partial, s.modules)
	for rel := range missing {
		a.rows[rel] = nil
	}
	if prior == nil {
		if err := s.cold(ctx, a); err != nil {
			return err
		}
	} else {
		if err := s.extend(ctx, a, prior); err != nil {
			return err
		}
	}
	if missing[packageRelation] {
		a.requirements = s.requirements
		if err := a.packageEvidence(ctx); err != nil {
			return err
		}
	}
	if err := a.resolve(ctx); err != nil {
		return err
	}
	if prior != nil {
		a.include(prior)
	}
	a.finish()
	if prior == nil {
		s.liveMark = mark
	}
	s.live = a
	return nil
}

// answers reports whether this analysis was built for exactly want's
// relations over the same files.
func (a *analysis) answers(want demand, prefix string) bool {
	if a.prefix != prefix {
		return false
	}
	for _, rel := range semantic {
		if want[rel] != a.request[rel] {
			return false
		}
	}
	return true
}

// scopeInventory applies the inventory and folder prefix to a once, excluding
// every file outside a.prefix and returning the known files inside scope. Both
// cold and extend call it so excluded files are always recorded identically.
func (s *Source) scopeInventory(a *analysis, emitUncertain bool) []File {
	if a.prefix == "" {
		if emitUncertain {
			for _, f := range s.modules.uncertain {
				a.omit(f, "inventory_partial")
			}
		}
		return s.modules.known
	}
	for _, f := range s.modules.uncertain {
		if relation.MatchesPrefix(f.Path, a.prefix) {
			if emitUncertain {
				a.omit(f, "inventory_partial")
			}
		} else {
			a.exclude(f)
		}
	}
	var scoped []File
	for _, f := range s.modules.known {
		if relation.MatchesPrefix(f.Path, a.prefix) {
			scoped = append(scoped, f)
		} else {
			a.exclude(f)
		}
	}
	return scoped
}

func (s *Source) cold(ctx context.Context, a *analysis) error {
	return s.coldFiles(ctx, a, s.scopeInventory(a, true))
}

const authorityChunk = 64

func (s *Source) checkpoint(ctx context.Context, i int) error {
	if i > 0 && i%authorityChunk == 0 {
		return s.valid(ctx)
	}
	return ctx.Err()
}

// Syntax is acquired before any analysis is charged, so parse scratch never
// competes with the analysis of earlier files. Omissions keep file order.
func (s *Source) coldFiles(ctx context.Context, a *analysis, files []File) error {
	root := fingerprint(s.id.RootID, s.id.Visibility, s.id.SnapshotID, s.version)
	reader := s.declarationReader()
	type input struct {
		entry  *entry
		reason string
	}
	inputs := make([]input, len(files))
	defer func() {
		for _, in := range inputs {
			if in.entry != nil {
				s.cache.unpin(in.entry)
			}
		}
	}()
	for ord, f := range files {
		if err := s.checkpoint(ctx, ord); err != nil {
			return err
		}
		if _, ok := providers[f.Lang]; !ok {
			inputs[ord].reason = "missing_grammar"
			continue
		}
		if f.Size > MaxFileBytes {
			inputs[ord].reason = "oversized"
			continue
		}
		e, err := s.cache.get(ctx, key{s.id.RootID, s.id.Visibility, s.version, f}, s.parser, s.view, s.transient)
		switch {
		case errors.Is(err, errParse), errors.Is(err, ErrSyntax):
			inputs[ord].reason = "parse_error"
			continue
		case errors.Is(err, ErrLimit):
			inputs[ord].reason = "resource_limit"
			continue
		case err != nil:
			return err
		}
		inputs[ord].entry = e
	}
	for ord, f := range files {
		e := inputs[ord].entry
		if e == nil {
			a.omit(f, inputs[ord].reason)
			continue
		}
		inputs[ord].entry = nil
		u := e.data
		var summary *declarationSummary
		if len(a.request) == 1 && a.request["definitions"] {
			summary = reader.declarations(e, f, a.moduleIndex.knownModuleNames(f)[0])
		}
		// A summary left by an earlier statement saves work, not room: charging
		// less for it would keep files that a fresh session leaves out.
		if err := s.charge(ctx, a.request.estimate(u)); err != nil {
			s.cache.unpin(e)
			if errors.Is(err, ErrLimit) {
				a.omit(f, "resource_limit")
				continue
			}
			return err
		}
		s.releases = append(s.releases, func() { s.cache.unpin(e) })
		if summary != nil {
			a.projectDeclarations(root, u, summary)
			continue
		}
		if err := a.index(ctx, root, u); err != nil {
			return err
		}
		s.cache.remember(ctx, e, a.docs[len(a.docs)-1])
	}
	return nil
}

func (s *Source) extend(ctx context.Context, a, prior *analysis) error {
	s.scopeInventory(a, false)
	for _, gap := range prior.omissions {
		if gap.file.Path != "" {
			if gap.reason == "visibility_recovery" {
				a.recordOmission(gap.file, gap.reason)
			} else {
				a.omit(gap.file, gap.reason)
			}
		}
	}
	for _, d := range prior.docs {
		// Old rows stay charged. Scratch used for the new projection is admitted
		// before rebuilding transient bindings from the pinned syntax.
		if err := s.charge(ctx, a.request.estimate(d.unit)); err != nil {
			return err
		}
		if err := a.index(ctx, fingerprint(s.id.RootID, s.id.Visibility, s.id.SnapshotID, s.version), d.unit); err != nil {
			return err
		}
	}
	return nil
}

func (a *analysis) include(prior *analysis) {
	if !a.request.bindings() && prior.request.bindings() {
		for i, d := range prior.docs {
			a.docs[i].returns = d.returns
		}
	}
	for rel := range prior.request {
		a.rows[rel] = prior.rows[rel]
		a.request[rel] = true
	}
	for k, v := range prior.counts {
		if k.relation != "files" && slices.Contains(semantic, k.relation) {
			a.counts[k] = v
		}
	}
	for _, row := range prior.rows["diagnostics"] {
		if row[diagnosticRelation] != "files" {
			a.rows["diagnostics"] = append(a.rows["diagnostics"], row)
		}
	}
}

type omission struct {
	file   File
	reason string
}
