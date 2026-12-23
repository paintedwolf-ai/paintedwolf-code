package graph

import (
	"path"
	"slices"
	"strings"
)

type imported struct {
	node, nameNode int
	invalid        bool
	module, name   string
	origins        []decl
	certainty      certainty
	leftOutSet     string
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
		nameNode := -1
		if symbol != "" {
			nameNode = lastNamedLeaf(d.unit, j, symbol)
		}
		bindNamed(d, j, nameNode, name, symbol, alias)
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
	bindNamed(d, i, -1, module, name, alias)
}

func bindNamed(d *document, i, nameNode int, module, name, alias string) {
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
	table[key] = imported{i, nameNode, invalid, module, name, matched, cert, leftOutSet}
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
	if len(d.importOrigins(full)) > 0 {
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

func rustCrateRoot(d *document) []string {
	lang := d.unit.file.Lang
	roots := []string{"lib"}
	if lang == "rust" {
		roots = []string{"lib", "main"}
	}
	dir := path.Dir(d.unit.file.Path)
	for cur := dir; ; cur = path.Dir(cur) {
		prefix := ""
		if cur != "." {
			prefix = strings.ReplaceAll(cur, "/", ".") + "."
		}
		for _, entry := range roots {
			if len(d.analysis.modules[moduleKey(lang, prefix+entry)]) > 0 {
				if cur == "." {
					return nil
				}
				return strings.Split(cur, "/")
			}
		}
		if cur == "." {
			break
		}
	}
	for cur := dir; cur != "."; cur = path.Dir(cur) {
		if path.Base(cur) == "src" {
			return strings.Split(cur, "/")
		}
	}
	return nil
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
	root := rustCrateRoot(d)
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
