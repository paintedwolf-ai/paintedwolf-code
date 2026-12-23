package graph

import (
	"path"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

type imported struct {
	node, nameNode int
	invalid        bool
	module, name   string
	origins        []decl
}

func (d *document) loadImport(i int) {
	if loadLanguageImport(d, i) {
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
		if has(webLanguages, d.unit.file.Lang) {
			d.webImport(i)
		}
	case "import_statement":
		if d.unit.file.Lang == "python" {
			for j := d.unit.first[i]; j != 0; j = d.unit.next[j] {
				name, alias := d.importName(j)
				d.bind(j, name, "", alias)
			}
		} else if has(webLanguages, d.unit.file.Lang) {
			d.webImport(i)
		}
	case "import_spec":
		d.goImport(i)
	case "use_declaration":
		if !has("rust cairo", d.unit.file.Lang) {
			return
		}
		bindRustCairoUse(d, i)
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
		bindNamed(d, i, lastNamedLeaf(d.unit, i, name[k+1:]), name[:k], name[k+1:], alias)
	}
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
	bindNamed(d, i, -1, module, name, alias)
}

func bindNamed(d *document, i, nameNode int, module, name, alias string) {
	matched := d.importRow(i, module, name, alias)
	invalid := module == "" || alias == "" || alias == "*"
	if invalid {
		matched = nil
	}
	imp := imported{i, nameNode, invalid, module, name, matched}
	if has("export_specifier namespace_export", d.unit.nodes[i].Kind) {
		d.forward(i, alias, imp)
		return
	}
	key := symbol{d.owner[i], alias}
	if _, ok := d.imports[key]; ok {
		imp.invalid, imp.origins = true, nil
		d.gap(i, "imports", "duplicate_binding")
	}
	d.imports[key] = imp
}

// importRow reports an import of a module, or of the member name in it, and
// returns the module's origins.
func (d *document) importRow(i int, module, name, alias string) []decl {
	matched, cert, requirement := d.importOrigins(module)
	var target any
	resolution := "unresolved"
	if cert == certain && len(matched) == 1 {
		resolution = "resolved"
		target = matched[0].file
		d.analysis.emit("edges", d.ids[i], matched[0].id, relation.EdgeImports, "proven", d.ids[i])
	} else if cert == uncertainAmbiguous || len(matched) > 1 {
		resolution = "ambiguous"
		d.gap(i, "imports", "ambiguous_import")
	} else {
		d.gap(i, "imports", "unresolved_import")
	}
	d.analysis.emit("imports", d.ids[i], d.unit.file.Path, int64(d.unit.nodes[i].Line), module, name, nullable(alias), target, nullable(requirement), resolution)
	return matched
}

func (d *document) mask(i int, name string) {
	if name == "" {
		return
	}
	key := symbol{d.owner[i], name}
	d.masks[key] = append(d.masks[key], i)
}

func bindRustCairoUse(d *document, i int) {
	j := d.unit.field(i, "argument")
	if j < 0 {
		d.gap(i, "imports", "unsupported_import")
		return
	}
	if d.unit.nodes[j].Kind == "use_wildcard" {
		return
	}
	pathNode, alias := j, ""
	if d.unit.nodes[j].Kind == "use_as_clause" {
		pathNode = d.unit.field(j, "path")
		alias = d.unit.name(d.unit.field(j, "alias"))
	}
	if pathNode < 0 || d.unit.nodes[pathNode].Kind != "scoped_identifier" {
		d.gap(i, "imports", "unsupported_import")
		return
	}
	segs := rustModulePath(d, i, d.unit.name(pathNode))
	if len(segs) == 0 {
		return
	}
	full := strings.Join(segs, ".")
	if matched, _, _ := d.importOrigins(full); len(matched) > 0 {
		if alias == "" {
			alias = segs[len(segs)-1]
		}
		d.bind(i, full, "", alias)
		return
	}
	if len(segs) >= 2 {
		member := segs[len(segs)-1]
		if alias == "" {
			alias = member
		}
		bindNamed(d, i, d.unit.field(pathNode, "name"), strings.Join(segs[:len(segs)-1], "."), member, alias)
		return
	}
	if alias == "" {
		alias = segs[0]
	}
	d.bind(i, full, "", alias)
}

func lastNamedLeaf(u *unit, root int, want string) int {
	if want == "" {
		return -1
	}
	if u.first[root] == 0 && u.raw(root) == want {
		return root
	}
	found := -1
	for j := root + 1; j < len(u.nodes) && u.nodes[j].Start < u.nodes[root].End; j++ {
		if u.first[j] == 0 && u.raw(j) == want {
			found = j
		}
	}
	return found
}

func isCrateEntry(f File) bool {
	base := path.Base(f.Path)
	if f.Lang == "rust" {
		return base == "lib.rs" || base == "main.rs"
	}
	return f.Lang == "cairo" && base == "lib.cairo"
}

func rustModulePath(d *document, i int, raw string) []string {
	segs := strings.Split(raw, "::")
	if len(segs) == 0 {
		return nil
	}
	root := d.analysis.layout.crateRoot(d.unit.file)
	if segs[0] == "crate" {
		return append(slices.Clone(root), segs[1:]...)
	}
	if segs[0] != "super" {
		return segs
	}
	up := 0
	for up < len(segs) && segs[up] == "super" {
		up++
	}
	var cur []string
	if isCrateEntry(d.unit.file) {
		cur = slices.Clone(root)
	} else if d.module != "" {
		cur = strings.Split(d.module, ".")
	}
	var mods []string
	for owner := d.owner[i]; owner != 0; owner = d.owner[owner] {
		if d.unit.nodes[owner].Kind == "mod_item" {
			mods = append(mods, d.definitions[owner].name)
		}
	}
	slices.Reverse(mods)
	cur = append(cur, mods...)
	if len(cur)-up < len(root) {
		return nil
	}
	return append(slices.Clone(cur[:len(cur)-up]), segs[up:]...)
}
