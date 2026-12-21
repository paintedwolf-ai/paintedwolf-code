package graph

import (
	"context"
	"errors"
)

// Summarize files in path order, keeping peak transient memory to one file at
// a time. Parses, summaries and retained exports are charged as they grow.
func (s *Source) streamFiles(ctx context.Context, v *summaryView) error {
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
		e, err := s.readSummary(ctx, key{s.id.RootID, s.id.Visibility, s.version, f}, v.packages)
		if err != nil {
			switch {
			case errors.Is(err, ErrLimit):
				v.omissions = append(v.omissions, omission{f, "resource_limit"})
			case errors.Is(err, errParse), errors.Is(err, ErrSyntax):
				v.omissions = append(v.omissions, omission{f, "parse_error"})
			default:
				return err
			}
			continue
		}
		if err := s.includeFile(ctx, v, e); err != nil {
			s.cache.unpin(e)
			if errors.Is(err, ErrLimit) {
				v.omissions = append(v.omissions, omission{f, "resource_limit"})
				continue
			}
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
