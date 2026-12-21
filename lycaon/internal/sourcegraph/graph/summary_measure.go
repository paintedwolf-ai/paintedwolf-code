package graph

import (
	"context"
	"unsafe"
)

// MeasureSummaryBytes builds a fileSummary for one file and returns both its
// accounted bytes() charge and its exact Go in-memory size (struct, slice
// backing arrays, and retained string bytes).
func MeasureSummaryBytes(ctx context.Context, p Parser, f File, src []byte, inventory []File) (charged, measured int64, err error) {
	syn, err := p.Parse(ctx, f, src)
	if err != nil {
		return 0, 0, err
	}
	u, err := compact(f, src, syn)
	if err != nil {
		return 0, 0, err
	}
	m, err := summarize(ctx, u, packagesOf(inventory))
	if err != nil {
		return 0, 0, err
	}
	return m.bytes(), exactSummaryBytes(m), nil
}

func exactSummaryBytes(m *fileSummary) int64 {
	var n int64
	n += int64(unsafe.Sizeof(*m))
	n += int64(len(m.context) + len(m.exports.file.Path) + len(m.exports.file.Lang) + len(m.exports.file.Digest) + len(m.exports.module))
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
