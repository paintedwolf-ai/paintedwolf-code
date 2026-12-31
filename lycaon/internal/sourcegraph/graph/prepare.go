package graph

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// prepareParsers loads one-time per-process parser state for the files this
// load will actually parse. Queries on files, cached analyses, or cached
// syntax entries load no extra parsers.
func (s *Source) prepareParsers(ctx context.Context, tables []string, want demand, prefix string) error {
	loader, ok := s.parser.(ParserLoader)
	if !ok || len(s.inventory) == 0 {
		return nil
	}
	if len(want) == 0 && !slices.Contains(tables, "comparison") {
		return nil
	}
	if s.live != nil && s.live.answers(want, relation.Room(ctx)) {
		return nil
	}
	var pending []File
	for _, f := range s.inventory {
		if prefix != "" && !strings.HasPrefix(f.Path, prefix) {
			continue
		}
		if _, supported := providers[f.Lang]; !supported || f.Size > MaxFileBytes {
			continue
		}
		if s.cache != nil {
			k := key{s.version, f}
			if s.cache.has(k) {
				continue
			}
		}
		pending = append(pending, f)
	}
	if len(pending) == 0 {
		return nil
	}
	return loader.PrepareParsers(ctx, pending)
}

// analyze keeps one analysis, built for exactly the relations, files and room
// asked for. It is never extended: a statement gets the rows it would get alone.
func (s *Source) analyze(ctx context.Context, want demand) error {
	if s.live != nil && s.live.answers(want, relation.Room(ctx)) {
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
	a.room = relation.Room(ctx)
	a.files(s.inventory, s.partial)
	switch {
	case s.bind != nil:
		a.layout = s.bind.layout
	case s.named != nil:
		a.layout = *s.named
	default:
		var err error
		if a.layout, err = s.layoutFrom(ctx, s.listed, want.bindings() || want["packages"], &s.liveReleases); err != nil {
			return err
		}
	}
	if selected, ok := s.view.(overlay); ok {
		a.prefix = selected.prefix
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
	if err := a.resolve(ctx, s); err != nil {
		return err
	}
	a.finish()
	s.live = a
	return nil
}

// answers reports whether this analysis was built for exactly want's
// relations and room.
func (a *analysis) answers(want demand, room int64) bool {
	if a.room != room {
		return false
	}
	for _, rel := range semantic {
		if want[rel] != a.request[rel] {
			return false
		}
	}
	return true
}

const authorityChunk = 64

func (s *Source) checkpoint(ctx context.Context, i int) error {
	if i > 0 && i%authorityChunk == 0 {
		return s.valid(ctx)
	}
	return ctx.Err()
}

// input is the syntax of one file, or why there is none.
type input struct {
	entry  *entry
	reason string
}

// maxAhead bounds the parse scratch of the files that are read at once.
const maxAhead = 20 << 20

// Syntax is acquired before any analysis is charged, so parse scratch never
// competes with the analysis of earlier files. Omissions keep file order.
func (s *Source) cold(ctx context.Context, a *analysis) error {
	inputs := make([]input, len(s.inventory))
	defer func() { s.unpin(inputs) }()
	if err := s.syntax(ctx, inputs); err != nil {
		return err
	}
	root := fingerprint(s.id.RootID, s.id.Visibility, s.id.SnapshotID, s.version)
	for ord, f := range s.inventory {
		if a.layout.unknownPackage(f) {
			a.omitWithLoss(f, "inventory_partial", pythonPathLoss(f.Path))
			continue
		}
		e := inputs[ord].entry
		if e == nil {
			a.omit(f, inputs[ord].reason)
			continue
		}
		inputs[ord].entry = nil
		if err := s.chargeTo(ctx, &s.liveReleases, a.request.estimate(e.data)); err != nil {
			s.cache.unpin(e)
			if errors.Is(err, ErrLimit) {
				a.omit(f, "resource_limit")
				continue
			}
			return err
		}
		s.liveReleases = append(s.liveReleases, func() { s.cache.unpin(e) })
		if err := a.index(ctx, root, e.data); err != nil {
			return err
		}
	}
	return nil
}

func (s *Source) unpin(inputs []input) {
	for i := range inputs {
		if inputs[i].entry != nil {
			s.cache.unpin(inputs[i].entry)
			inputs[i].entry = nil
		}
	}
}

// syntax reads several files at once. When one finds no room, it gives up those
// after it and reads on one at a time, so the files that are left out never
// depend on which read came first.
func (s *Source) syntax(ctx context.Context, inputs []input) error {
	workers := MaxWorkers
	for next := 0; next < len(inputs); {
		from, scratch := next, int64(0)
		for ; next < len(inputs) && next-from < workers; next++ {
			scratch += parseBytes(s.inventory[next].Size)
			if next > from && scratch > maxAhead {
				break
			}
			if err := s.checkpoint(ctx, next); err != nil {
				return err
			}
		}
		read := inputs[from:next]
		errs := make([]error, len(read))
		var reads sync.WaitGroup
		for i := range read {
			reads.Go(func() { read[i], errs[i] = s.input(ctx, s.inventory[from+i]) })
		}
		reads.Wait()
		if err := cmp.Or(errs...); err != nil {
			return err
		}
		limited := slices.IndexFunc(read, func(in input) bool { return in.reason == "resource_limit" })
		if workers > 1 && limited >= 0 {
			s.unpin(read[limited:])
			next, workers = from+limited, 1
		}
	}
	return nil
}

func (s *Source) input(ctx context.Context, f File) (input, error) {
	if _, ok := providers[f.Lang]; !ok {
		return input{reason: "missing_grammar"}, nil
	}
	if f.Size > MaxFileBytes {
		return input{reason: "oversized"}, nil
	}
	e, err := s.cache.get(ctx, key{s.version, f}, s.parser, s.view, s.transient)
	switch {
	case errors.Is(err, errParse), errors.Is(err, ErrSyntax):
		return input{reason: "parse_error"}, nil
	case errors.Is(err, ErrSourceChanged):
		return input{reason: "source_changed"}, nil
	case errors.Is(err, ErrLimit):
		return input{reason: "resource_limit"}, nil
	}
	return input{entry: e}, err
}

type omission struct {
	file   File
	reason string
	// loss is what a file with a syntax error may hide. Of any other file
	// nothing is known.
	loss *loss
	// header is the package that the file is known to declare.
	header string
}
