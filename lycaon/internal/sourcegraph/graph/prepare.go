package graph

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// analyze keeps one analysis, built for exactly the relations, files and room
// asked for. It is never extended: a statement gets the rows it would get alone.
func (s *Source) analyze(ctx context.Context, want demand, prefix string, navigation *callIndex) error {
	var ext *summaryView
	if s.prefixBind != nil {
		ext = s.prefixBind.index
	}
	if navigation == nil && s.live != nil && s.live.answers(want, prefix, ext, relation.Room(ctx)) {
		return nil
	}
	s.dropLive()
	defer func() {
		if s.live == nil {
			rollbackSlice(&s.liveReleases, 0)
		}
	}()
	request := demand{}
	for _, rel := range semantic {
		if want[rel] {
			request[rel] = true
		}
	}
	a := newAnalysis(make(rows), request)
	a.prefix = prefix
	a.extIndex = ext
	a.room = relation.Room(ctx)
	a.files(s.inventory, s.partial)
	switch {
	case ext != nil:
		a.layout = ext.layout
	case s.named != nil:
		a.layout = *s.named
	default:
		var err error
		if a.layout, err = s.layoutFrom(ctx, s.listed, want.bindings() || want["packages"], &s.liveReleases); err != nil {
			return err
		}
	}
	a.unreadManifests()
	for rel := range request {
		a.rows[rel] = nil
	}
	a.emitPackages()
	if request.syntax() {
		if err := s.cold(ctx, a); err != nil {
			return err
		}
	}
	if navigation != nil {
		if err := navigation.declarations(ctx, s, a); err != nil {
			return err
		}
		a.navigation = navigation
	}
	if err := a.resolve(ctx, s); err != nil {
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
	s.callRowsBuilt += uint64(len(a.rows["calls"]))
	a.finish()
	s.live = a
	return nil
}

// answers reports whether this analysis was built for exactly want's
// relations over the same files, export-index state and room.
func (a *analysis) answers(want demand, prefix string, ext *summaryView, room int64) bool {
	if a.prefix != prefix || a.extIndex != ext || a.room != room {
		return false
	}
	for _, rel := range semantic {
		if want[rel] != a.request[rel] {
			return false
		}
	}
	return true
}

func (s *Source) cold(ctx context.Context, a *analysis) error {
	if a.prefix == "" {
		return s.coldFiles(ctx, a, s.inventory)
	}
	var scoped []File
	for _, f := range s.inventory {
		if relation.MatchesPrefix(f.Path, a.prefix) {
			scoped = append(scoped, f)
		}
	}
	return s.coldFiles(ctx, a, scoped)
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
		case errors.Is(err, ErrSourceChanged):
			inputs[ord].reason = "source_changed"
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
		cost := a.request.estimate(u)
		if len(a.request) == 1 && a.request["definitions"] {
			summary = reader.declarations(e, f, a.layout.moduleNames(f)[0])
			if summary != nil {
				cost = 4096 + int64(len(summary.items))*512
			}
		}
		if err := s.chargeTo(ctx, &s.liveReleases, cost); err != nil {
			s.cache.unpin(e)
			if errors.Is(err, ErrLimit) {
				a.omit(f, "resource_limit")
				continue
			}
			return err
		}
		s.liveReleases = append(s.liveReleases, func() { s.cache.unpin(e) })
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

type omission struct {
	file   File
	reason string
	// loss is what a file with a syntax error may hide. Of any other file
	// nothing is known.
	loss *loss
}
