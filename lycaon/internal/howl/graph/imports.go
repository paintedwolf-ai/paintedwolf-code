package graph

import (
	"path"
	"strings"
)

type imported struct {
	invalid      bool
	module, name string
	origins      []binding
}

func (d *document) loadImport(i int) {
	if d.languageImport(i) {
		return
	}
	switch d.nodes[i].Kind {
	case "import_from_statement":
		module := d.field(i, "module_name")
		if module < 0 {
			d.gap(i, "imports", "unsupported_import")
			return
		}
		for j := d.first[i]; j != 0; j = d.next[j] {
			if j == module {
				continue
			}
			name, alias := d.importName(j)
			d.bind(j, d.relative(d.name(module)), name, alias)
		}
	case "export_statement":
		if has("javascript typescript", d.file.Lang) {
			d.webImport(i)
		}
	case "import_statement":
		if d.file.Lang == "python" {
			for j := d.first[i]; j != 0; j = d.next[j] {
				name, alias := d.importName(j)
				d.bind(j, name, "", alias)
			}
		} else if has("javascript typescript", d.file.Lang) {
			d.webImport(i)
		}
	case "import_spec":
		m := d.name(d.field(i, "path"))
		alias := d.name(d.field(i, "name"))
		if alias == "" {
			alias = path.Base(m)
		}
		d.bind(i, strings.ReplaceAll(m, "/", "."), "", alias)
	case "use_declaration":
		j := d.field(i, "argument")
		if j < 0 {
			d.gap(i, "imports", "unsupported_import")
			return
		}
		name, alias := d.importName(j)
		if d.nodes[j].Kind == "scoped_identifier" {
			name = d.name(j)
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
		if !has("java kotlin", d.file.Lang) {
			return
		}
		text := strings.TrimSuffix(strings.TrimSpace(d.raw(i)), ";")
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
	source := d.field(i, "source")
	if source < 0 {
		return
	}
	name := d.name(source)
	if strings.HasPrefix(name, ".") {
		name = path.Clean(path.Join(path.Dir(d.file.Path), name))
		if ext := path.Ext(name); has(".js .ts .tsx .jsx", ext) {
			name = strings.TrimSuffix(name, ext)
		}
	}
	name = strings.ReplaceAll(name, "/", ".")
	for j := i + 1; j < len(d.nodes) && d.nodes[j].Start < d.nodes[i].End; j++ {
		if !has("import_specifier export_specifier", d.nodes[j].Kind) {
			continue
		}
		symbol, alias := d.importName(j)
		if strings.HasPrefix(strings.TrimSpace(d.raw(i)), "export type ") || strings.HasPrefix(strings.TrimSpace(d.raw(i)), "import type ") || strings.HasPrefix(d.raw(j), "type ") {
			d.mask(j, alias)
			continue
		}
		d.bind(j, name, symbol, alias)
	}
}

func (d *document) importName(j int) (string, string) {
	alias := d.name(d.field(j, "alias"))
	name := d.name(d.field(j, "name", "path"))
	if name == "" {
		name = d.name(j)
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
	prefix := strings.Split(strings.ReplaceAll(path.Dir(d.file.Path), "/", "."), ".")
	rest := strings.TrimLeft(m, ".")
	count := len(m) - len(rest) - 1
	if path.Dir(d.file.Path) == "." || count >= len(prefix) {
		// A relative import cannot cross the attached package boundary.
		return ""
	}
	return strings.Trim(strings.Join(prefix[:len(prefix)-count], ".")+"."+rest, ".")
}

func (d *document) bind(i int, module, name, alias string) {
	matched := d.importOrigins(module)
	invalid := module == "" || alias == "" || alias == "*" || len(matched) > MaxCandidates
	if invalid {
		matched = nil
	}
	key := symbol{d.owner[i], alias}
	table := d.imports
	if d.nodes[i].Kind == "export_specifier" {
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
	table[key] = imported{invalid, module, name, matched}
	var target any
	resolution := "unresolved"
	if len(matched) == 1 {
		resolution = "resolved"
		target = matched[0].doc.file.Path
		d.analysis.emit("edges", d.ids[i], matched[0].id(), "imports", "proven", d.ids[i])
	} else if len(matched) > 1 {
		resolution = "ambiguous"
		d.gap(i, "imports", "ambiguous_import")
	} else {
		d.gap(i, "imports", "unresolved_import")
	}
	d.analysis.emit("imports", d.ids[i], d.file.Path, int64(d.nodes[i].Line), module, nullable(alias), target, resolution)
}

func (d *document) mask(i int, name string) {
	if name == "" {
		return
	}
	key := symbol{d.owner[i], name}
	d.masks[key] = append(d.masks[key], i)
}

// Follow only explicit one-to-one value reexports. Never choose an origin
// through a cycle, an unresolved module or a competing local declaration.
func webOrigin(imp imported, name string) ([]binding, string) {
	for range MaxCandidates {
		if len(imp.origins) != 1 {
			return nil, "ambiguous_module"
		}
		origin := imp.origins[0]
		key := symbol{origin.index, name}
		direct := origin.doc.symbols[key]
		forwarding, ok := origin.doc.reexports[key]
		if !ok {
			var visible []binding
			for _, b := range direct {
				if b.exported() {
					visible = append(visible, b)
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
		imp, name = forwarding, forwarding.name
	}
	return nil, "reexport_limit"
}
