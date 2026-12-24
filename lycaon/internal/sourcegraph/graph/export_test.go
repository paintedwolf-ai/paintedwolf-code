package graph

import (
	"context"
	"slices"
	"strings"
	"unsafe"
)

// MeasureFileSummary builds a fileSummary for one file and returns its
// accounted bytes() charge, its exact measured in-memory size (struct, slice
// backing arrays, and retained string bytes), declaration count, and site count.
func MeasureFileSummary(ctx context.Context, p Parser, f File, src []byte, inventory []File) (charged, measured int64, decls, sites int, err error) {
	syn, err := p.Parse(ctx, f, src)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	u, err := compact(f, src, syn)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	m, err := summarize(ctx, u, layoutOf(inventory))
	if err != nil {
		return 0, 0, 0, 0, err
	}
	return m.bytes(), measuredSummaryBytes(m), len(m.exports.decls), m.sites.sites, nil
}

func measuredSummaryBytes(m *fileSummary) int64 {
	var n int64
	n += int64(unsafe.Sizeof(*m))
	n += int64(len(m.context) + len(m.exports.file.Path) + len(m.exports.file.Lang) + len(m.exports.file.Digest) + len(m.exports.module) + len(m.exports.root.Kind) + len(m.exports.root.Field))
	n += int64(cap(m.exports.modules)) * int64(unsafe.Sizeof(""))
	for _, s := range m.exports.modules {
		n += int64(len(s))
	}
	n += int64(cap(m.exports.modified)) * int64(unsafe.Sizeof(""))
	for _, s := range m.exports.modified {
		n += int64(len(s))
	}
	n += int64(cap(m.exports.packages)) * int64(unsafe.Sizeof(packageExport{}))
	for _, p := range m.exports.packages {
		n += int64(len(p.name))
	}
	n += int64(cap(m.exports.goFunctions)) * int64(unsafe.Sizeof(goFuncExport{}))
	for _, g := range m.exports.goFunctions {
		n += int64(len(g.dir) + len(g.pkg) + len(g.name))
	}
	n += int64(cap(m.exports.decls)) * int64(unsafe.Sizeof(summaryDecl{}))
	for _, d := range m.exports.decls {
		n += int64(len(d.name) + len(d.qualified) + len(d.kind))
		n += int64(cap(d.params.labels)) * int64(unsafe.Sizeof(""))
		for _, s := range d.params.labels {
			n += int64(len(s))
		}
		n += int64(cap(d.params.literal)) * int64(unsafe.Sizeof(""))
		for _, s := range d.params.literal {
			n += int64(len(s))
		}
	}
	n += int64(cap(m.exports.reexports)) * int64(unsafe.Sizeof(reexportEntry{}))
	for _, r := range m.exports.reexports {
		n += int64(len(r.alias) + len(r.module) + len(r.name))
	}
	n += int64(cap(m.sites.unresolved)) * int64(unsafe.Sizeof(unresolvedSites{}))
	n += int64(cap(m.sites.calls)) * int64(unsafe.Sizeof(invocation{}))
	for _, c := range m.sites.calls {
		n += int64(len(c.use) + len(c.deferred.lang) + len(c.deferred.module) + len(c.deferred.name) + len(c.deferred.dir) + len(c.deferred.pkg))
		n += int64(cap(c.deferred.args.labels)) * int64(unsafe.Sizeof(""))
		for _, s := range c.deferred.args.labels {
			n += int64(len(s))
		}
		n += int64(cap(c.deferred.args.literal)) * int64(unsafe.Sizeof(""))
		for _, s := range c.deferred.args.literal {
			n += int64(len(s))
		}
	}
	return n
}

// SummaryContextForTest returns the cache-key context string for f under inventory.
func SummaryContextForTest(f File, inventory []File) string {
	return summaryContext(f, layoutOf(inventory))
}

// SummaryCallRow captures a call row emitted from fileSummary binding,
// including bound site, caller, and callee identities.
type SummaryCallRow struct {
	Caller, Callee, Path       string
	Line, Col                  int64
	ReturnedSet                bool
	Returned                   int64
	SiteID, CallerID, CalleeID string
	ResultUse, Lang            string
}

// SummaryDefRow captures a definition row emitted from fileSummary exports,
// including its bound declaration identity.
type SummaryDefRow struct {
	ID, Name, QualifiedName, Kind, Path string
	Line, Col                           int64
	Lang                                string
}

// SummaryBindOut holds the bound rows and counts from summarizing and binding a
// workspace through Cache.readSummary + summaryView without altering production
// canProject/streamModules eligibility.
type SummaryBindOut struct {
	Calls         []SummaryCallRow
	Defs          []SummaryDefRow
	Unresolved    map[string]int
	DeferredCount int
}

// SummarizeAndBindForTest exercises Cache.readSummary + summaryView + bindDeferred
// directly for any language without enabling production non-Python streaming.
func SummarizeAndBindForTest(ctx context.Context, cache *Cache, view View, p Parser) (SummaryBindOut, error) {
	files, err := view.Files(ctx, ReadsPath)
	if err != nil {
		return SummaryBindOut{}, err
	}
	sorted := slices.Clone(files)
	slices.SortFunc(sorted, func(a, b File) int { return strings.Compare(a.Path, b.Path) })
	id := view.Identity()
	s := NewSourceWithBudget(cache, view, p, nil)
	defer func() { _ = s.Close() }()
	root := fingerprint(id.RootID, id.Visibility, id.SnapshotID, p.Version())
	layout, err := s.layoutFrom(ctx, sorted, true, &s.releases)
	if err != nil {
		return SummaryBindOut{}, err
	}
	sorted = slices.DeleteFunc(sorted, func(f File) bool { return f.Lang == "" })
	v := &summaryView{
		root:       root,
		charge:     s.chargeTo,
		byPath:     map[string]*exportFile{},
		modules:    map[namespace][]*exportFile{},
		pkgEntries: map[namespace][]pkgDeclEntry{},
		goFuncs:    map[goFunction][]pkgDeclEntry{},
		goFiles:    map[string][]goFile{},
		layout:     layout,
	}
	v.leftOut.init(false, nil, layout.unread)
	var releases []func()
	defer rollbackSlice(&releases, 0)
	for _, f := range sorted {
		k := key{root: id.RootID, visibility: id.Visibility, parser: p.Version(), file: f}
		e, err := s.readSummaryPass(ctx, k, layout, false)
		if err != nil {
			return SummaryBindOut{}, err
		}
		err = v.copyFileExports(ctx, s, e.module, &releases, nil)
		cache.unpin(e)
		if err != nil {
			return SummaryBindOut{}, err
		}
	}
	out := SummaryBindOut{Unresolved: map[string]int{}}
	note := func(string, string) {}
	for _, ef := range v.files {
		k := key{root: id.RootID, visibility: id.Visibility, parser: p.Version(), file: ef.file}
		e, err := s.readSummaryPass(ctx, k, layout, true)
		if err != nil {
			return SummaryBindOut{}, err
		}
		m := e.module
		prefix := filePrefix(root, m.exports.file)
		for _, b := range m.exports.decls {
			out.Defs = append(out.Defs, SummaryDefRow{
				ID:            nodeID(prefix, b.index, b.node),
				Name:          b.name,
				QualifiedName: b.qualified,
				Kind:          b.kind,
				Path:          m.exports.file.Path,
				Line:          int64(b.node.Line),
				Col:           int64(b.node.Column),
				Lang:          m.exports.file.Lang,
			})
		}
		unres := 0
		for _, left := range m.sites.unresolved {
			unres += left.count
		}
		for _, site := range m.sites.calls {
			var target decl
			var resolved bool
			if site.target >= 0 {
				target = v.declFrom(m.exports.file, m.exports.decls[site.target])
				resolved = true
			} else if site.deferred.kind != deferNone {
				out.DeferredCount++
				opts, basis := bindDeferred(v, note, m.caller(), site.deferred)
				if proven(opts, basis) {
					target = opts[0]
					resolved = true
				}
			}
			if !resolved {
				unres++
				continue
			}
			owner := m.exports.decls[site.owner]
			row := SummaryCallRow{
				Caller:    owner.qualified,
				Callee:    target.qualified,
				Path:      m.exports.file.Path,
				Line:      int64(site.node.Line),
				Col:       int64(site.node.Column),
				SiteID:    nodeID(prefix, site.index, site.node),
				CallerID:  nodeID(prefix, owner.index, owner.node),
				CalleeID:  target.id,
				ResultUse: site.use,
				Lang:      m.exports.file.Lang,
			}
			if ret, ok := site.returned.(int64); ok {
				row.ReturnedSet = true
				row.Returned = ret
			}
			out.Calls = append(out.Calls, row)
		}
		if unres > 0 {
			out.Unresolved[m.exports.file.Path] = unres
		}
		cache.unpin(e)
	}
	return out, nil
}

// NamedCall is a call that counts and the span of the name it calls.
type NamedCall struct {
	Start, End int
	Name       string
}

// KnownCalls returns the calls that count in one file, and which names a call
// the parser could not read can have. The last result is nil in a file without
// a syntax error.
func KnownCalls(ctx context.Context, p Parser, f File, src []byte) ([]NamedCall, func(string) bool, error) {
	syn, err := p.Parse(ctx, f, src)
	if err != nil {
		return nil, nil, err
	}
	u, err := compact(f, src, syn)
	if err != nil {
		return nil, nil, err
	}
	var out []NamedCall
	for i, n := range u.nodes {
		if !providers[f.Lang].call(n.Kind) || !u.recognizedCall(i) || !u.formSite(i) {
			continue
		}
		if at := u.calledNode(i); at != i {
			out = append(out, NamedCall{u.nodes[at].Start, u.nodes[at].End, u.name(at)})
		}
	}
	if !u.malformed {
		return out, nil, nil
	}
	return out, u.loss.hides, nil
}
