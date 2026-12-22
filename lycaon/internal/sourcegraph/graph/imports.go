package graph

import (
	"path"
	"strings"
)

type imported struct {
	node         int
	invalid      bool
	module, name string
	origins      []decl
	certainty    certainty
	leftOutSet   string
}

func (d *document) loadImport(i int) {
	if d.languageImport(i) {
		return
	}
	switch d.unit.nodes[i].Kind {
	case "import_from_statement":
		module := d.unit.field(i, "module_name")
		if module < 0 {
			d.gap(i, "imports", "unsupported_import")
			return
		}
		for j := d.unit.first[i]; j != 0; j = d.unit.next[j] {
			if j == module {
				continue
			}
			name, alias := d.importName(j)
			d.bind(j, d.relative(d.unit.name(module)), name, alias)
		}
	case "export_statement":
		if has("javascript typescript", d.unit.file.Lang) {
			d.webImport(i)
		}
	case "import_statement":
		if d.unit.file.Lang == "python" {
			for j := d.unit.first[i]; j != 0; j = d.unit.next[j] {
				name, alias := d.importName(j)
				d.bind(j, name, "", alias)
			}
		} else if has("javascript typescript", d.unit.file.Lang) {
			d.webImport(i)
		}
	case "import_spec":
		m := d.unit.name(d.unit.field(i, "path"))
		alias := d.unit.name(d.unit.field(i, "name"))
		if alias == "" {
			alias = path.Base(m)
		}
		d.bind(i, strings.ReplaceAll(m, "/", "."), "", alias)
	case "use_declaration":
		j := d.unit.field(i, "argument")
		if j < 0 {
			d.gap(i, "imports", "unsupported_import")
			return
		}
		name, alias := d.importName(j)
		if d.unit.nodes[j].Kind == "scoped_identifier" {
			name = d.unit.name(j)
			alias = name
		}
		if k := strings.LastIndex(name, "::"); k >= 0 {
			if alias == name {
				alias = name[k+2:]
			}
			d.bind(i, strings.ReplaceAll(name[:k], "::", "."), name[k+2:], alias)
		} else {
			d.gap(i, "imports", "unsupported_import")
		}
	case "import_declaration", "import_header":
		if !has("java kotlin", d.unit.file.Lang) {
			return
		}
		text := strings.TrimSuffix(strings.TrimSpace(d.unit.raw(i)), ";")
		parts := strings.Fields(text)
		if len(parts) < 2 {
			return
		}
		name := parts[1]
		if len(parts) >= 3 && name == "static" {
			name = parts[2]
		}
		k := strings.LastIndex(name, ".")
		if k < 0 {
			return
		}
		alias := name[k+1:]
		if len(parts) > 3 && parts[len(parts)-2] == "as" {
			alias = parts[len(parts)-1]
		}
		d.bind(i, name[:k], name[k+1:], alias)
	}
}

func (d *document) webImport(i int) {
	source := d.unit.field(i, "source")
	if source < 0 {
		return
	}
	name := d.unit.name(source)
	if strings.HasPrefix(name, ".") {
		name = path.Clean(path.Join(path.Dir(d.unit.file.Path), name))
		if ext := path.Ext(name); has(".js .ts .tsx .jsx", ext) {
			name = strings.TrimSuffix(name, ext)
		}
	}
	name = strings.ReplaceAll(name, "/", ".")
	typeOnly := strings.HasPrefix(strings.TrimSpace(d.unit.raw(i)), "export type ") || strings.HasPrefix(strings.TrimSpace(d.unit.raw(i)), "import type ")
	for j := i + 1; j < len(d.unit.nodes) && d.unit.nodes[j].Start < d.unit.nodes[i].End; j++ {
		var symbol, alias string
		switch d.unit.nodes[j].Kind {
		case "import_specifier", "export_specifier":
			symbol, alias = d.importName(j)
		case "namespace_import":
			// The module itself is bound; a member call resolves through
			// the module's own exports.
			alias = d.namespaceAlias(j)
		default:
			continue
		}
		if typeOnly || strings.HasPrefix(d.unit.raw(j), "type ") {
			d.mask(j, alias)
			continue
		}
		d.bind(j, name, symbol, alias)
	}
}

func (d *document) namespaceAlias(j int) string {
	for k := d.unit.first[j]; k != 0; k = d.unit.next[k] {
		if d.unit.nodes[k].Kind == "identifier" {
			return d.unit.name(k)
		}
	}
	return ""
}

func (d *document) importName(j int) (string, string) {
	alias := d.unit.name(d.unit.field(j, "alias"))
	name := d.unit.name(d.unit.field(j, "name", "path"))
	if name == "" {
		name = d.unit.name(j)
	}
	if alias == "" {
		alias = name
	}
	return name, alias
}

func (d *document) relative(m string) string {
	if !strings.HasPrefix(m, ".") {
		return m
	}
	pkg := d.module
	if path.Base(d.unit.file.Path) != "__init__.py" {
		pkg = ""
		if i := strings.LastIndex(d.module, "."); i >= 0 {
			pkg = d.module[:i]
		}
	}
	rest := strings.TrimLeft(m, ".")
	up := len(m) - len(rest) - 1
	parts := strings.Split(pkg, ".")
	if pkg == "" || up >= len(parts) {
		// A relative import cannot leave its top-level package.
		return ""
	}
	return strings.Trim(strings.Join(parts[:len(parts)-up], ".")+"."+rest, ".")
}

func (d *document) bind(i int, module, name, alias string) {
	matched, cert, leftOutSet := d.importOrigins(module)
	invalid := module == "" || alias == "" || alias == "*" || len(matched) > MaxCandidates
	if invalid {
		matched = nil
	}
	key := symbol{d.owner[i], alias}
	table := d.imports
	if d.unit.nodes[i].Kind == "export_specifier" {
		if d.reexports == nil {
			d.reexports = map[symbol]imported{}
		}
		table = d.reexports
	}
	if _, ok := table[key]; ok {
		invalid = true
		matched = nil
		d.gap(i, "imports", "duplicate_binding")
	}
	table[key] = imported{i, invalid, module, name, matched, cert, leftOutSet}
	var target any
	resolution := "unresolved"
	if cert == certain && len(matched) == 1 {
		resolution = "resolved"
		target = matched[0].file
		d.analysis.emit("edges", d.ids[i], matched[0].id, "imports", "proven", d.ids[i])
	} else if cert == uncertainAmbiguous || len(matched) > 1 {
		resolution = "ambiguous"
		d.gap(i, "imports", "ambiguous_import")
	} else {
		d.gap(i, "imports", "unresolved_import")
	}
	d.analysis.emit("imports", d.ids[i], d.unit.file.Path, int64(d.unit.nodes[i].Line), module, nullable(alias), target, resolution)
}

func (d *document) mask(i int, name string) {
	if name == "" {
		return
	}
	key := symbol{d.owner[i], name}
	d.masks[key] = append(d.masks[key], i)
}

// Follow only explicit one-to-one value reexports. Never choose an origin
// through a cycle, an unresolved module, an omitted file that could define
// the same module, or a competing local declaration.
func (a *analysis) webOrigin(lang string, imp imported, name string) ([]decl, string) {
	return resolveWebOrigin(a.origins, a.noteLeftOut, lang, imp.origins, imp.certainty, imp.leftOutSet, name)
}

func resolveWebOrigin(o origins, noteLeftOut func(lang, set string), lang string, matched []decl, cert certainty, leftOutSet, name string) ([]decl, string) {
	for range MaxCandidates {
		if cert == uncertainLeftOut {
			noteLeftOut(lang, leftOutSet)
			return nil, "origin_left_out"
		}
		if cert == uncertainOutsideScope {
			return nil, "outside_scope"
		}
		if cert != certain || len(matched) != 1 {
			return nil, "ambiguous_module"
		}
		origin := matched[0]
		direct := o.originDecls(origin, name)
		forwarding, ok := o.originReexport(origin, name)
		if !ok {
			var visible []decl
			for _, dec := range direct {
				if dec.exported {
					visible = append(visible, dec)
					if len(visible) > MaxCandidates {
						break
					}
				}
			}
			return visible, "import_binding"
		}
		if len(direct) > 0 {
			return nil, "conflicting_export"
		}
		if forwarding.invalid {
			return nil, "ambiguous_module"
		}
		matched, cert, leftOutSet = o.moduleOrigins(lang, forwarding.module)
		name = forwarding.name
	}
	return nil, "reexport_limit"
}
