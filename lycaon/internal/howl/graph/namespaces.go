package graph

import (
	"path"
	"strings"
)

type goFunction struct{ dir, pkg, name string }

type namespace struct{ lang, name string }

// Index declared packages and static containers independently of file names.
// The index is scoped to this immutable inventory and cannot outlive a lease.
func (a *analysis) namespaces() {
	a.goFunctions = map[goFunction][]binding{}
	a.packages = map[namespace][]binding{}
	for _, d := range a.docs {
		if d.malformed {
			continue
		}
		pkg := ""
		for i := d.first[0]; i != 0; i = d.next[i] {
			switch d.nodes[i].Kind {
			case "package_declaration", "package_header", "package_clause":
				pkg = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(d.raw(i), "package"), ";"))
			case "package_statement":
				if d.packageName == "" {
					d.packageName = d.name(d.field(i, "name"))
				} else {
					d.packageName = "?"
				}
			case "list_lit":
				if d.file.Lang == "clojure" && d.raw(d.first[i]) == "ns" {
					pkg = d.name(d.next[d.first[i]])
				}
			case "namespace_definition":
				pkg = d.name(d.field(i, "name"))
			}
		}
		add := func(name string, index int) {
			if name == "" {
				return
			}
			k := namespace{d.file.Lang, name}
			a.packages[k] = append(a.packages[k], d.definitions[index])
		}
		if d.file.Lang == "go" && pkg != "" {
			d.packageName = pkg
			for i := d.first[0]; i > 0; i = d.next[i] {
				b, ok := d.definitions[i]
				if !ok || d.nodes[i].Kind != "function_declaration" || b.name == "init" {
					continue
				}
				key := goFunction{path.Dir(d.file.Path), pkg, b.name}
				a.goFunctions[key] = append(a.goFunctions[key], b)
			}
		}
		if has("kotlin scala php clojure", d.file.Lang) {
			add(pkg, 0)
		}
		for i := 1; i < len(d.nodes); i++ {
			b, ok := d.definitions[i]
			if !ok || b.kind != "class" || d.owner[i] != 0 {
				continue
			}
			switch d.file.Lang {
			case "java", "scala", "c_sharp", "kotlin":
				add(strings.TrimPrefix(pkg+"."+b.name, "."), i)
			case "elixir":
				add(b.name, i)
			}
		}
	}
}

func (d *document) importOrigins(module string) []binding {
	if module == "" {
		return nil
	}
	if has("java c_sharp kotlin scala php elixir clojure", d.file.Lang) {
		return d.analysis.packages[namespace{d.file.Lang, module}]
	}
	if d.file.Lang == "rust" {
		if mods := d.symbols[symbol{0, module}]; len(mods) == 1 && d.nodes[mods[0].index].Kind == "mod_item" {
			return mods
		}
	}
	docs := d.analysis.modules[module]
	var origins []binding
	for _, candidate := range docs {
		if candidate.malformed {
			continue
		}
		if candidate.file.Lang == d.file.Lang || has("typescript javascript", candidate.file.Lang) && has("typescript javascript", d.file.Lang) {
			origins = append(origins, candidate.definitions[0])
			if len(origins) > MaxCandidates {
				break
			}
		}
	}
	return origins
}

func (d *document) languageImport(i int) bool {
	switch d.nodes[i].Kind {
	case "using_directive":
		if d.file.Lang != "c_sharp" {
			return false
		}
		key := d.field(i, "name")
		if key > 0 && d.next[key] > 0 {
			d.bind(i, d.name(d.next[key]), "", d.name(key))
		}
	case "import_specification":
		if d.file.Lang != "dart" {
			return false
		}
		children := d.children(i)
		if len(children) != 2 || d.nodes[children[1]].Kind != "identifier" {
			d.gap(i, "imports", "unsupported_import")
			return true
		}
		target := d.name(children[0])
		module := path.Join(path.Dir(d.file.Path), strings.TrimSuffix(target, ".dart"))
		d.bind(i, strings.ReplaceAll(module, "/", "."), "", d.name(children[1]))
	case "arrow_renamed_identifier":
		if d.file.Lang != "scala" {
			return false
		}
		root := d.ancestor(i, "import_declaration")
		if root < 0 {
			return true
		}
		var segments []string
		for j := d.first[root]; j > 0; j = d.next[j] {
			if d.nodes[j].Field == "path" {
				segments = append(segments, d.name(j))
			}
		}
		d.bind(i, strings.Join(segments, "."), d.name(d.field(i, "name")), d.name(d.field(i, "alias")))
	case "namespace_use_clause":
		if d.file.Lang != "php" || !strings.HasPrefix(d.raw(d.nodes[i].Parent), "use function ") {
			return false
		}
		full := d.name(d.first[i])
		split := strings.LastIndex(full, "\\")
		if split <= 0 {
			return true
		}
		alias := d.name(d.field(i, "alias"))
		if alias == "" {
			alias = full[split+1:]
		}
		d.bind(i, full[:split], full[split+1:], alias)
	default:
		return false
	}
	return true
}

func (d *document) static(b binding) bool {
	switch d.file.Lang {
	case "java", "groovy", "c_sharp", "hack", "apex":
		for j := b.doc.first[b.index]; j > 0; j = b.doc.next[j] {
			if has("modifiers modifier static_modifier", b.doc.nodes[j].Kind) && has(b.doc.raw(j), "static") {
				return true
			}
		}
		return false
	case "ruby":
		return b.doc.nodes[b.index].Kind == "singleton_method"
	}
	return true
}
