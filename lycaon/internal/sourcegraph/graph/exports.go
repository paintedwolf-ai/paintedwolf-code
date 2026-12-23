package graph

import (
	"cmp"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/ecosystem"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// emitPackages reports what the manifests say.
func (a *analysis) emitPackages() {
	if !a.request["packages"] {
		return
	}
	rows := a.layout.rows.sorted()
	for _, r := range rows {
		a.emit("packages", r.id(), r.path, int64(r.line), r.role(), r.ecosystem, r.name, r.version, nullable(r.local))
	}
	k := scope{"", "packages"}
	t := a.counts[k]
	t.count = int64(len(rows))
	a.counts[k] = t
}

// emitExports reports the names that another project can import from the
// packages declared here.
func (a *analysis) emitExports() {
	if !a.request["exports"] {
		return
	}
	for _, r := range a.layout.rows.sorted() {
		if !r.declares {
			continue
		}
		if r.ecosystem == ecosystem.Go {
			a.goExports(r)
		} else {
			a.webPackageExports(r)
		}
	}
}

func (a *analysis) goExports(r packageRow) {
	golang := a.layout.golang
	root := path.Dir(r.path)
	for _, dir := range slices.Sorted(maps.Keys(a.goFiles)) {
		if module, ok := golang.moduleRoot(dir); !ok || module != root {
			continue
		}
		importPath := golang.importPathOf(root, dir)
		clause, ok := goImportable(a.goFiles[dir])
		if !ok || clause == "main" || strings.Contains("/"+dir+"/", "/vendor/") || strings.Contains("/"+importPath+"/", "/internal/") {
			continue
		}
		for _, f := range a.goFiles[dir] {
			if f.pkg != clause || isGoTest(f.path) {
				continue
			}
			d := a.docByPath[f.path]
			for _, i := range slices.Sorted(maps.Keys(d.decls)) {
				if dec := d.decls[i]; i != 0 && dec.exported && d.unit.goTopLevel(i) {
					a.emit("exports", r.id(), importPath, clause, dec.name, dec.id, dec.file, int64(dec.node.Line))
				}
			}
		}
	}
}

// goTopLevel reports a declaration of the package itself, not one inside a
// function or a type.
func (u *unit) goTopLevel(i int) bool {
	for p := u.nodes[i].Parent; p > 0; p = u.nodes[p].Parent {
		if !has("type_declaration const_declaration var_declaration var_spec_list const_spec var_spec type_spec type_alias", u.nodes[p].Kind) {
			return false
		}
	}
	return true
}

func (a *analysis) webPackageExports(r packageRow) {
	dir := path.Dir(r.path)
	for _, e := range a.layout.web.entryPoints(dir) {
		module := path.Join(r.name, e.sub)
		var origins []decl
		cert := certain
		if e.place == placeHere {
			origins, cert, _ = a.origins.moduleOrigins("javascript", e.file)
		}
		if cert != certain || len(origins) != 1 {
			a.gap(File{Path: r.path, Lang: "javascript"}, "exports", "unresolved_entry", "resolution", int64(r.line), nil, nil)
			continue
		}
		lines := map[string]decl{}
		a.webNamesOf(origins[0], lines, map[string]bool{})
		for _, name := range slices.Sorted(maps.Keys(lines)) {
			at := lines[name]
			web := exportSearch{origins: a.origins, noteLeftOut: func(string, string) {}, lang: "javascript", passed: map[string]bool{}}
			found, reason := web.exported(origins[0], name, 0)
			if len(found) == 0 {
				if reason != relation.ReasonImportBinding {
					a.gap(File{Path: at.file, Lang: "javascript"}, "exports", string(reason), "resolution", int64(at.node.Line), nil, nil)
				}
				a.emit("exports", r.id(), module, nil, name, nil, at.file, int64(at.node.Line))
			}
			for _, dec := range found {
				a.emit("exports", r.id(), module, nil, name, dec.id, dec.file, int64(dec.node.Line))
			}
		}
	}
}

// webNamesOf adds the names that a module exports, each with the statement that
// does so. A star passes on everything but the default.
func (a *analysis) webNamesOf(origin decl, names map[string]decl, passed map[string]bool) {
	d := a.docByPath[origin.file]
	if d == nil || passed[origin.file] {
		return
	}
	star := len(passed) > 0
	passed[origin.file] = true
	add := func(name string, i int) {
		if _, have := names[name]; !have && !(star && name == webDefault) {
			names[name] = decl{file: origin.file, node: d.unit.nodes[i]}
		}
	}
	for i, dec := range d.decls {
		if i != 0 && d.owner[i] == 0 && dec.exported {
			add(dec.name, i)
		}
	}
	for k, to := range d.reexports {
		if k.scope == 0 {
			add(k.name, to.node)
		}
	}
	for _, specifier := range d.stars {
		to := a.origins.locate("javascript", origin.file, specifier)
		if to.place != placeHere {
			continue
		}
		if next, cert, _ := a.origins.moduleOrigins("javascript", to.name); cert == certain && len(next) == 1 {
			a.webNamesOf(next[0], names, passed)
		}
	}
}

// webEntryPoint is a path that a package can be imported by, below its name.
type webEntryPoint struct {
	sub, file string
	place     importPlace
}

// entryPoints lists what package.json offers to importers. A package without
// an exports field offers its main module. Its other files can be imported by
// their paths, which name no interface of the package.
func (w webLayout) entryPoints(dir string) []webEntryPoint {
	p := w.packages[dir]
	if !p.sealed {
		file, place := w.entry(dir, "")
		if place != placeHere && !slices.ContainsFunc(p.mains, webScript) {
			return nil
		}
		return []webEntryPoint{{"", file, place}}
	}
	var out []webEntryPoint
	for _, e := range p.exports {
		sub := strings.TrimPrefix(strings.TrimPrefix(e.key, "."), "/")
		if !slices.ContainsFunc(e.targets, webScript) {
			continue
		}
		if !strings.Contains(sub, "*") {
			file, place := w.entry(dir, sub)
			out = append(out, webEntryPoint{sub, file, place})
			continue
		}
		for _, target := range e.targets {
			for _, stem := range w.starred(dir, target) {
				at := strings.Replace(sub, "*", stem, 1)
				if file, place := w.entry(dir, at); place == placeHere {
					out = append(out, webEntryPoint{at, file, place})
				}
			}
		}
	}
	slices.SortFunc(out, func(a, b webEntryPoint) int { return cmp.Compare(a.sub, b.sub) })
	return slices.CompactFunc(out, func(a, b webEntryPoint) bool { return a.sub == b.sub })
}

func webScript(target string) bool { return webStem(target) != target }

// starred lists what the * of a target stands for in the files of dir.
func (w webLayout) starred(dir, target string) []string {
	pattern, ok := within(dir, webStem(target))
	if !ok {
		return nil
	}
	var out []string
	for _, p := range []string{pattern, w.source(dir, pattern)} {
		before, after, star := strings.Cut(p, "*")
		if !star {
			continue
		}
		for file := range w.files {
			if len(file) > len(before)+len(after) && strings.HasPrefix(file, before) && strings.HasSuffix(file, after) {
				out = append(out, file[len(before):len(file)-len(after)])
			}
		}
	}
	return out
}
