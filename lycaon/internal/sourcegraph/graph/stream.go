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
// summaries and retained modules are charged to the budget as they grow.
func (s *Source) streamModules(ctx context.Context, v *moduleView) error {
	ctx, cancel := context.WithCancel(ctx)
	var pending []pendingSummary
	var scratch int64
	defer func() {
		cancel()
		for _, job := range pending {
			if result := <-job.result; result.e != nil {
				s.cache.unpin(result.e)
			}
		}
	}()
	receive := func() error {
		job := pending[0]
		pending = pending[1:]
		scratch -= job.scratch
		r := <-job.result
		if r.err != nil {
			switch {
			case errors.Is(r.err, ErrLimit):
				v.omissions = append(v.omissions, omission{job.file, "resource_limit"})
			case errors.Is(r.err, errParse), errors.Is(r.err, ErrSyntax):
				v.omissions = append(v.omissions, omission{job.file, "parse_error"})
			default:
				return r.err
			}
			return nil
		}
		return s.includeModule(ctx, v, r.e)
	}
	for ord, f := range s.inventory {
		if err := s.checkpoint(ctx, ord); err != nil {
			return err
		}
		if f.Lang != "python" {
			v.other = append(v.other, f)
			continue
		}
		if f.Size > MaxFileBytes {
			v.omissions = append(v.omissions, omission{f, "oversized"})
			continue
		}
		cost := parseBytes(f.Size)
		for len(pending) > 0 && (len(pending) >= MaxWorkers || scratch+cost > 20<<20) {
			if err := receive(); err != nil {
				return err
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
func (s *Source) includeModule(ctx context.Context, v *moduleView, e *entry) error {
	m := e.module
	s.releases = append(s.releases, func() { s.cache.unpin(e) })
	v.visited += m.sites.sites + len(m.exports.decls)
	v.docs = append(v.docs, m)
	v.byPath[m.exports.file.Path] = m
	for _, name := range m.exports.modules {
		k := moduleKey(m.exports.file.Lang, name)
		v.modules[k] = append(v.modules[k], m)
	}
	if err := s.charge(ctx, int64(128*(len(m.exports.decls)+len(m.exports.modified)+len(m.exports.packages)+len(m.exports.goFunctions)+len(m.exports.reexports)))); err != nil {
		return err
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
