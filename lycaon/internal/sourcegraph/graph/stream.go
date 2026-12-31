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
	for _, f := range s.modules.uncertain {
		v.omissions = append(v.omissions, omission{f, "inventory_partial"})
	}
	for ord, f := range s.modules.known {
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
			e, err := s.readSummary(ctx, key{s.id.RootID, s.id.Visibility, s.version, f}, v.moduleIndex)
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
	v.visited += m.sites + len(m.defs)
	v.docs = append(v.docs, m)
	if m.recovered {
		v.byPath[m.file.Path] = nil
	} else {
		v.byPath[m.file.Path] = m
	}
	names := v.moduleIndex.knownModuleNames(m.file)
	for _, name := range names {
		if _, exists := v.modules[name]; exists || m.recovered {
			v.modules[name] = nil
		} else {
			v.modules[name] = m
		}
	}
	if err := s.charge(ctx, int64(128*(len(m.defs)+len(m.modified)))); err != nil {
		return err
	}
	v.writes.include(m.modified)
	for i, d := range m.defs {
		if !d.top {
			continue
		}
		for _, name := range names {
			k := externalName{name, d.name}
			if _, exists := v.exports[k]; exists {
				v.exports[k] = nil
			} else {
				v.exports[k] = &m.defs[i]
			}
		}
	}
	return nil
}
