package graph

import (
	"path"
	"strings"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

type imported struct {
	node         int
	invalid      bool
	complete     bool
	module, name string
	relativeBase string
	packageOnly  bool
	origins      []binding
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
		rawModule := d.unit.name(module)
		relativeBase, packageOnly, resolvedModule := resolveRelativePythonImport(d.unit.file.Path, d.module, rawModule)
		var paths []string
		if relativeBase != "" {
			paths = pythonModulePaths(relativeBase, packageOnly)
		}
		for j := d.unit.first[i]; j != 0; j = d.unit.next[j] {
			if j == module {
				continue
			}
			name, alias := d.importName(j)
			d.bindWithPaths(j, resolvedModule, paths, relativeBase, packageOnly, name, alias)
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
		goDir := ""
		if m != "" {
			goDir = path.Clean(m)
		}
		d.bindWithPaths(i, strings.ReplaceAll(m, "/", "."), []string{goDir}, "", false, "", alias)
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

// resolveWebImportPaths resolves a JavaScript/TypeScript import specifier.
// Relative specifiers resolve strictly by path from filePath's directory using
// the web file extensions; folder specifiers (., ./, .., trailing /, /., /..)
// check only that folder's index.* files so they never match a sibling file;
// bare specifiers return an empty non-nil candidate list so they stay
// unresolved with a gap instead of matching local files.
func resolveWebImportPaths(filePath, specifier string) (candidates []string, displayModule string) {
	if specifier == "" {
		return []string{}, ""
	}
	isRelative := specifier == "." || specifier == ".." || strings.HasPrefix(specifier, "./") || strings.HasPrefix(specifier, "../")
	if !isRelative {
		return []string{}, strings.ReplaceAll(specifier, "/", ".")
	}
	isFolder := specifier == "." || specifier == ".." || strings.HasSuffix(specifier, "/") || strings.HasSuffix(specifier, "/.") || strings.HasSuffix(specifier, "/..")
	cleaned := path.Clean(path.Join(path.Dir(filePath), specifier))
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return []string{}, ""
	}
	if isFolder {
		base := path.Join(cleaned, "index")
		displayModule = "index"
		if cleaned != "." {
			displayModule = strings.ReplaceAll(cleaned, "/", ".")
		}
		return []string{base + ".js", base + ".jsx", base + ".ts", base + ".tsx"}, displayModule
	}
	if cleaned == "." {
		return []string{}, ""
	}
	base := cleaned
	if ext := path.Ext(base); has(".js .ts .tsx .jsx", ext) {
		base = strings.TrimSuffix(base, ext)
	}
	candidates = []string{base + ".js", base + ".jsx", base + ".ts", base + ".tsx"}
	return candidates, strings.ReplaceAll(base, "/", ".")
}

func (d *document) webImport(i int) {
	source := d.unit.field(i, "source")
	if source < 0 {
		return
	}
	candidates, name := resolveWebImportPaths(d.unit.file.Path, d.unit.name(source))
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
		case "identifier":
			parent := d.unit.nodes[j].Parent
			if parent < 0 || d.unit.nodes[parent].Kind != "import_clause" {
				continue
			}
			symbol, alias = "default", d.unit.name(j)
		default:
			continue
		}
		if typeOnly || strings.HasPrefix(d.unit.raw(j), "type ") {
			d.mask(j, alias)
			continue
		}
		d.bindWithPaths(j, name, candidates, "", false, symbol, alias)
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

func (d *document) bind(i int, module, name, alias string) {
	d.bindWithPaths(i, module, nil, "", false, name, alias)
}

func (d *document) bindWithPaths(i int, module string, paths []string, relativeBase string, packageOnly bool, name, alias string) {
	matched, complete := d.importOrigins(module, paths)
	invalid := module == "" || alias == "" || alias == "*" || len(matched) > MaxCandidates
	if invalid {
		matched = nil
		complete = false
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
		complete = false
		d.gap(i, "imports", "duplicate_binding")
	}
	table[key] = imported{i, invalid, complete, module, name, relativeBase, packageOnly, matched}
	var target any
	resolution := "unresolved"
	switch {
	case len(matched) == 1 && complete:
		resolution = "resolved"
		target = matched[0].doc.unit.file.Path
		d.analysis.emit("edges", d.ids[i], matched[0].id(), relation.EdgeImports, "proven", d.ids[i])
	case len(matched) > 1 || (len(matched) == 1 && !complete):
		resolution = "ambiguous"
		d.gap(i, "imports", "ambiguous_import")
	default:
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
func (a *analysis) webOrigin(imp imported, name string) ([]binding, string) {
	for range MaxCandidates {
		if len(imp.origins) != 1 || !imp.complete {
			return nil, "ambiguous_module"
		}
		origin := imp.origins[0]
		if name == "default" {
			return defaultExports(origin.doc.unit, origin.doc.definitions), "import_binding"
		}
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

// webExportStatement inspects a JS/TS export_statement node from its syntax
// tree, returning its exported declaration or value node (or 0) and whether
// the statement is a default export (handling arbitrary whitespace between
// `export` and `default`).
func (u *unit) webExportStatement(i int) (decl int, isDefault bool) {
	if i <= 0 || u.nodes[i].Kind != "export_statement" {
		return 0, false
	}
	decl = u.field(i, "declaration", "value")
	if decl <= 0 {
		return 0, false
	}
	lead := strings.Fields(u.text[u.nodes[i].Start:u.nodes[decl].Start])
	isDefault = len(lead) >= 2 && lead[0] == "export" && lead[1] == "default"
	return decl, isDefault
}

// defaultExports returns the named function or class declarations directly
// exported by top-level `export default` statements in u. Any non-declaration
// default export (such as an anonymous function or expression) yields nil so
// callers stay unresolved with a gap.
func defaultExports(u *unit, defs map[int]binding) []binding {
	var out []binding
	for i := u.first[0]; i != 0; i = u.next[i] {
		decl, isDefault := u.webExportStatement(i)
		if !isDefault {
			continue
		}
		declKind := u.nodes[decl].Kind
		if (declKind != "function_declaration" && declKind != "class_declaration") || u.field(decl, "name") <= 0 {
			return nil
		}
		b, ok := defs[decl]
		if !ok || b.name == "" || (b.kind != "function" && b.kind != "class") {
			return nil
		}
		out = append(out, b)
	}
	return out
}
