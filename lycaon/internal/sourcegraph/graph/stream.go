package graph

import (
	"context"
	"errors"
)

type acquired struct {
	e   *entry
	err error
}
type pendingSummary struct {
	file    File
	scratch int64
	result  chan acquired
}

// Admit at most four files, keeping enough headroom for completed summaries,
// concurrent graph work and the SQLite image. Publish in path order. Parses,
// summaries and retained exports are charged to the budget as they grow.
func (s *Source) streamFiles(ctx context.Context, v *summaryView) error {
	ctx, cancel := context.WithCancel(ctx)
	var pending []pendingSummary
	var scratch int64
	workers := MaxWorkers
	defer func() {
		cancel()
		for _, job := range pending {
			if result := <-job.result; result.e != nil {
				s.cache.unpin(result.e)
			}
		}
	}()
	accept := func(f File, r acquired) error {
		if r.err != nil {
			switch {
			case errors.Is(r.err, ErrLimit):
				v.omissions = append(v.omissions, omission{f, "resource_limit"})
			case errors.Is(r.err, errParse), errors.Is(r.err, ErrSyntax):
				v.omissions = append(v.omissions, omission{f, "parse_error"})
			default:
				return r.err
			}
			return nil
		}
		if err := s.includeFile(ctx, v, r.e); err != nil {
			s.cache.unpin(r.e)
			if errors.Is(err, ErrLimit) {
				v.omissions = append(v.omissions, omission{f, "resource_limit"})
				return nil
			}
			return err
		}
		return nil
	}
	drainSequential := func(firstFile File, firstRes acquired) error {
		// Concurrent parses may have temporarily crowded a tight invocation
		// budget. Drain in-flight work, switch to sequential mode, and retry
		// in path order so kept files are deterministic.
		workers = 1
		rest := pending
		pending = nil
		scratch = 0
		buffered := make([]acquired, len(rest))
		for i, p := range rest {
			buffered[i] = <-p.result
		}
		retryOne := func(f File, got acquired) error {
			if errors.Is(got.err, ErrLimit) {
				e, err := s.readSummary(ctx, key{s.id.RootID, s.id.Visibility, s.version, f}, v.packages)
				got = acquired{e, err}
			}
			return accept(f, got)
		}
		if err := retryOne(firstFile, firstRes); err != nil {
			for _, b := range buffered {
				if b.e != nil {
					s.cache.unpin(b.e)
				}
			}
			return err
		}
		for i, p := range rest {
			if err := retryOne(p.file, buffered[i]); err != nil {
				for _, b := range buffered[i+1:] {
					if b.e != nil {
						s.cache.unpin(b.e)
					}
				}
				return err
			}
		}
		return nil
	}
	receive := func() error {
		job := pending[0]
		pending = pending[1:]
		scratch -= job.scratch
		r := <-job.result
		if errors.Is(r.err, ErrLimit) && workers > 1 {
			return drainSequential(job.file, r)
		}
		if r.err == nil {
			err := s.includeFile(ctx, v, r.e)
			if err == nil {
				return nil
			}
			if errors.Is(err, ErrLimit) && workers > 1 {
				return drainSequential(job.file, r)
			}
			s.cache.unpin(r.e)
			if errors.Is(err, ErrLimit) {
				v.omissions = append(v.omissions, omission{job.file, "resource_limit"})
				return nil
			}
			return err
		}
		return accept(job.file, r)
	}
	for ord, f := range s.inventory {
		if err := s.checkpoint(ctx, ord); err != nil {
			return err
		}
		if _, ok := providers[f.Lang]; !ok {
			v.omissions = append(v.omissions, omission{f, "missing_grammar"})
			continue
		}
		if f.Size > MaxFileBytes {
			v.omissions = append(v.omissions, omission{f, "oversized"})
			continue
		}
		cost := parseBytes(f.Size)
		for len(pending) > 0 && (len(pending) >= workers || scratch+cost > 20<<20) {
			if err := receive(); err != nil {
				return err
			}
		}
		if workers == 1 {
			e, err := s.readSummary(ctx, key{s.id.RootID, s.id.Visibility, s.version, f}, v.packages)
			if err := accept(f, acquired{e, err}); err != nil {
				return err
			}
			continue
		}
		if len(pending) == 0 {
			if e, ok, err := s.readSummaryHit(ctx, key{s.id.RootID, s.id.Visibility, s.version, f}, v.packages); ok || err != nil {
				if err := accept(f, acquired{e, err}); err != nil {
					return err
				}
				continue
			}
		}
		scratch += cost
		job := pendingSummary{f, cost, make(chan acquired, 1)}
		pending = append(pending, job)
		go func() {
			e, err := s.readSummary(ctx, key{s.id.RootID, s.id.Visibility, s.version, f}, v.packages)
			job.result <- acquired{e, err}
		}()
	}
	for len(pending) > 0 {
		if err := receive(); err != nil {
			return err
		}
	}
	return ctx.Err()
}
func (s *Source) includeFile(ctx context.Context, v *summaryView, e *entry) error {
	m := e.module
	if err := s.charge(ctx, int64(128*(len(m.exports.decls)+len(m.exports.modified)+len(m.exports.packages)+len(m.exports.goFunctions)+len(m.exports.reexports)))); err != nil {
		return err
	}
	s.releases = append(s.releases, func() { s.cache.unpin(e) })
	v.visited += m.sites.sites + len(m.exports.decls)
	v.docs = append(v.docs, m)
	v.byPath[m.exports.file.Path] = m
	for _, name := range m.exports.modules {
		k := moduleKey(m.exports.file.Lang, name)
		v.modules[k] = append(v.modules[k], m)
	}
	v.writes.include(m.exports.modified)
	if !m.exports.recovered {
		slotByIdx := map[int]int{}
		for slot, d := range m.exports.decls {
			slotByIdx[d.index] = slot
		}
		for _, p := range m.exports.packages {
			if slot, ok := slotByIdx[p.index]; ok {
				k := namespace{m.exports.file.Lang, p.name}
				v.pkgEntries[k] = append(v.pkgEntries[k], pkgDeclEntry{file: m.exports.file, decl: m.exports.decls[slot]})
			}
		}
		for _, g := range m.exports.goFunctions {
			if g.slot >= 0 && g.slot < len(m.exports.decls) {
				k := goFunction{g.dir, g.pkg, g.name}
				v.goFuncs[k] = append(v.goFuncs[k], pkgDeclEntry{file: m.exports.file, decl: m.exports.decls[g.slot]})
			}
		}
	}
	return nil
}
