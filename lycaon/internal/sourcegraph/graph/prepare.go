package graph

import (
	"context"
	"errors"
	"slices"
)

// A lease pins each unit once. Later statements derive only newly requested
// rows from those units. Older exported slices are never reused as builders.
func (s *Source) analyze(ctx context.Context, want demand, navigation *callIndex) error {
	missing := demand{}
	for _, rel := range semantic {
		if want[rel] && (navigation != nil || s.live == nil || !s.live.request[rel]) {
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
	a.files(s.inventory, s.partial)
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
	if navigation != nil {
		if err := navigation.declarations(ctx, s, a); err != nil {
			return err
		}
		a.navigation = navigation
	}
	if err := a.resolve(ctx); err != nil {
		return err
	}
	if navigation != nil {
		a.navigation = nil
		navigation.admit = nil
		if navigation.err != nil {
			return navigation.err
		}
		if err := s.valid(ctx); err != nil {
			return err
		}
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

func (s *Source) cold(ctx context.Context, a *analysis) error {
	return s.coldFiles(ctx, a, s.inventory, 0)
}

const authorityChunk = 64

func (s *Source) checkpoint(ctx context.Context, i int) error {
	if i > 0 && i%authorityChunk == 0 {
		return s.valid(ctx)
	}
	return ctx.Err()
}

func (s *Source) coldFiles(ctx context.Context, a *analysis, files []File, visited int) error {
	root := fingerprint(s.id.RootID, s.id.Visibility, s.id.SnapshotID, s.version)
	reader := s.declarationReader()
	for ord, f := range files {
		if err := s.checkpoint(ctx, ord); err != nil {
			return err
		}
		if visited >= MaxNodes {
			a.omit(f, "node_limit")
			continue
		}
		if _, ok := providers[f.Lang]; !ok {
			a.omit(f, "missing_grammar")
			continue
		}
		if f.Size > MaxFileBytes {
			a.omit(f, "oversized")
			continue
		}
		e, err := s.cache.get(ctx, key{s.id.RootID, s.id.Visibility, s.version, f}, s.parser, s.view, s.transient)
		switch {
		case errors.Is(err, errParse), errors.Is(err, ErrSyntax):
			a.omit(f, "parse_error")
			continue
		case errors.Is(err, ErrLimit):
			a.omit(f, "resource_limit")
			continue
		case err != nil:
			return err
		}
		u := e.data
		visited += len(u.nodes)
		if visited > MaxNodes {
			s.cache.unpin(e)
			a.omit(f, "node_limit")
			continue
		}
		var summary *declarationSummary
		cost := a.request.estimate(u)
		if len(a.request) == 1 && a.request["definitions"] {
			summary = reader.declarations(e, f)
			if summary != nil {
				cost = 4096 + int64(len(summary.items))*512
			}
		}
		if err := s.charge(ctx, cost); err != nil {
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
	for _, gap := range prior.omissions {
		if gap.file.Path != "" {
			a.omit(gap.file, gap.reason)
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
		if row[2] != "files" {
			a.rows["diagnostics"] = append(a.rows["diagnostics"], row)
		}
	}
}

type omission struct {
	file   File
	reason string
}
