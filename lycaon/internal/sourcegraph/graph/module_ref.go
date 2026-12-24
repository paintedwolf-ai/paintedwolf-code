package graph

import "strings"

// anchor says what a written module name is counted from.
type anchor uint8

const (
	// asWritten names the module by itself.
	asWritten anchor = iota
	// inPackage is a relative Python import, named from the attached root.
	inPackage
	// fromCrate is a path that starts at the crate's root.
	fromCrate
	// inCrate is a Rust or Cairo path above the module that says it, named from
	// the attached root.
	inCrate
)

// moduleRef is a module as the file that refers to it says it. Where packages
// and crates begin depends on other files, so a sourceLayout turns it into the
// name the module is found under.
type moduleRef struct {
	name string
	from anchor
	// own is how many leading parts of name have to lie in the package or crate.
	own int
}

func dottedParts(name string) int {
	if name == "" {
		return 0
	}
	return strings.Count(name, ".") + 1
}

func joinDots(parts ...string) string {
	var out []string
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, ".")
}

func (m moduleRef) member(name string) moduleRef {
	m.name = joinDots(m.name, name)
	return m
}

// parent splits off the last part of the name.
func (m moduleRef) parent() (moduleRef, string) {
	cut := strings.LastIndexByte(m.name, '.')
	last := m.name[cut+1:]
	m.name = m.name[:max(cut, 0)]
	return m, last
}

// place is the name that a reference in f is looked up by. A reference that
// leaves its package or crate has none.
func (l sourceLayout) place(f File, m moduleRef) (string, bool) {
	switch m.from {
	case inPackage:
		root := strings.ReplaceAll(l.pythonRoot(f), "/", ".")
		if m.own <= dottedParts(root) {
			return "", false
		}
		if root != "" {
			return strings.TrimPrefix(m.name, root+"."), true
		}
	case fromCrate:
		return joinDots(strings.Join(l.crateRoot(f), "."), m.name), true
	case inCrate:
		if m.own < len(l.crateRoot(f)) {
			return "", false
		}
	}
	return m.name, m != moduleRef{}
}

// placed is a reference in f whose module is the name it is looked up by.
func (l sourceLayout) placed(f File, ref deferredRef) deferredRef {
	name, _ := l.place(f, ref.module)
	ref.module = moduleRef{name: name}
	return ref
}

// qualify names a declaration of a module. The first declaration of a file is
// the module itself, which a file without a module name calls by its path.
func qualify(f File, module string, index int, own string) string {
	if index != 0 {
		return joinDots(module, own)
	}
	if module == "" {
		return f.Path
	}
	return module
}

// inLayout gives a summary the names that the files around it decide.
func (m *fileSummary) inLayout(l sourceLayout) *fileSummary {
	out := *m
	f := m.exports.file
	out.exports.modules = l.moduleNames(f)
	out.exports.module = out.exports.modules[0]
	out.exports.decls = make([]summaryDecl, len(m.exports.decls))
	for i, d := range m.exports.decls {
		d.qualified = qualify(f, out.exports.module, d.index, d.qualified)
		if d.index == 0 {
			d.name = d.qualified
		}
		out.exports.decls[i] = d
	}
	out.exports.modified = make([]moduleRef, 0, len(m.exports.modified))
	for _, ref := range m.exports.modified {
		if name, ok := l.place(f, ref); ok {
			out.exports.modified = append(out.exports.modified, moduleRef{name: name})
		}
	}
	out.sites.calls = make([]invocation, len(m.sites.calls))
	for i, site := range m.sites.calls {
		site.deferred = l.placed(f, site.deferred)
		out.sites.calls[i] = site
	}
	return &out
}
