package graph

import (
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/callform"
)

// formTree is a unit as a callform.Tree.
type formTree struct{ unit *unit }

func forms(u *unit) formTree { return formTree{u} }

func (t formTree) Kind(i int) string { return t.unit.nodes[i].Kind }
func (t formTree) Parent(i int) int  { return t.unit.nodes[i].Parent }
func (t formTree) First(i int) int   { return t.unit.first[i] }
func (t formTree) Next(i int) int    { return t.unit.next[i] }
func (t formTree) Text(i int) string { return t.unit.raw(i) }

// lispLocalFunction reports a site inside the scope of a local function or
// macro binding that hides every outer function of that name. A flet or
// macrolet binding is not visible to the bindings beside it.
func (t formTree) lispLocalFunction(site int, name string) bool {
	u := t.unit
	for cur, p := site, u.nodes[site].Parent; p > 0; cur, p = p, u.nodes[p].Parent {
		if u.nodes[p].Kind != "list_lit" || u.first[p] == 0 || !has("flet macrolet", t.head(p)) {
			continue
		}
		bindings := u.next[u.first[p]]
		if bindings == 0 || cur == bindings {
			continue
		}
		for c := u.first[bindings]; c != 0; c = u.next[c] {
			if u.first[c] != 0 && strings.EqualFold(u.raw(u.first[c]), name) {
				return true
			}
		}
	}
	return false
}

// site reports a call that the grammar writes in a form of its own.
func (t formTree) site(i int) bool {
	u := t.unit
	n := u.nodes[i]
	first := u.first[i]
	switch u.file.Lang {
	case "dart":
		if n.Kind == "selector" {
			return first > 0 && u.nodes[first].Kind == "argument_part"
		}
	case "move":
		// A dot expression without arguments reads a field.
		if n.Kind == "dot_expression" {
			return u.field(i, "arguments") >= 0
		}
	case "ql":
		if n.Kind == "qualified_expr" {
			_, m := u.receiver(i)
			return m >= 0 && u.nodes[m].Kind == "predicateName"
		}
	case "powershell":
		if n.Kind == "invokation_expression" {
			for c := first; c != 0; c = u.next[c] {
				if u.nodes[c].Kind == "argument_list" {
					return true
				}
			}
			return false
		}
	}
	return callform.IsCall(u.file.Lang, t, i)
}

func (t formTree) quoted(i int) bool { return callform.Quoted(t, i) }

func (t formTree) recursiveBinding(i int) bool {
	return callform.RecursiveBinding(t.unit.file.Lang, t, i)
}

func (t formTree) head(i int) string { return callform.Head(t.unit.file.Lang, t, i) }

func (d *document) formDefinition(i int, tag Declaration) (Declaration, bool) {
	n := d.unit.nodes[i]
	switch d.unit.file.Lang {
	case "commonlisp", "scheme":
		if forms(d.unit).recursiveBinding(i) && !forms(d.unit).quoted(i) {
			return Declaration{Name: d.unit.name(d.unit.first[i]), Kind: "function"}, true
		}
	case "javascript", "typescript", "tsx", "vue":
		return webDefinition(d.unit, i, tag)
	case "clojure":
		if n.Kind == "list_lit" && (forms(d.unit).quoted(i) || d.unit.raw(d.unit.first[i]) == "ns") {
			return Declaration{}, false
		}
	case "r":
		if n.Kind == "function_definition" && n.Parent > 0 && d.unit.nodes[n.Parent].Kind == "binary_operator" && d.definitions[n.Parent].kind == "function" {
			return Declaration{}, false
		}
	case "jsonnet":
		if n.Kind == "bind" {
			key := d.unit.field(i, "function")
			if key < 0 {
				return Declaration{}, false
			}
			return Declaration{Name: d.unit.name(key), Kind: "function"}, true
		}
		if n.Kind == "field" {
			if d.unit.field(i, "function") >= 0 {
				tag.Kind = "function"
			} else {
				for c := d.unit.first[i]; c != 0; c = d.unit.next[c] {
					if d.unit.nodes[c].Kind == "anonymous_function" {
						tag.Kind = "function"
						break
					}
				}
			}
		}
	case "julia":
		// A short function definition may contain calls on both sides.
		// Only the left-hand call supplies the declaration name.
		if head := d.unit.first[i]; n.Kind == "assignment" && head > 0 && d.unit.nodes[head].Kind == "call_expression" {
			if name := d.unit.first[head]; name > 0 && d.unit.nodes[name].Kind == "identifier" {
				return Declaration{Name: d.unit.name(name), Kind: "function"}, true
			}
		}
	case "ocaml":
		if n.Kind == "let_binding" && d.unit.nodes[n.Parent].Kind == "value_definition" && d.definitions[n.Parent].kind == "function" && d.unit.first[n.Parent] == i {
			return Declaration{}, false
		}
		if n.Kind == "value_definition" {
			if inner := d.unit.first[i]; inner > 0 && d.unit.nodes[inner].Kind == "let_binding" && d.unit.next[inner] == 0 {
				pat := d.unit.field(inner, "pattern")
				if pat > 0 && d.unit.nodes[pat].Kind == "value_name" && d.unit.next[pat] > 0 && d.unit.nodes[d.unit.next[pat]].Kind == "parameter" {
					return Declaration{Name: d.unit.name(pat), Kind: "function"}, true
				}
			}
		}
		if n.Kind == "module_binding" {
			return Declaration{}, false
		}
		if n.Kind == "module_definition" {
			tag.Kind = "class"
		}
	case "elixir":
		if n.Kind == "call" && tag.Kind == "module" {
			tag.Kind = "class"
		}
	}
	return tag, true
}

func (d *document) formLookup(i int, target string) (string, bool) {
	if d.unit.file.Lang == "clojure" {
		return strings.ReplaceAll(target, "/", "."), true
	}
	if d.unit.file.Lang == "commonlisp" {
		target = strings.ReplaceAll(target, ":", ".")
	}
	head, tail, qualified := strings.Cut(target, ".")
	if !qualified {
		return target, true
	}
	switch d.unit.file.Lang {
	case "perl":
		if d.packageName != head {
			return "", false
		}
		return tail, true
	case "ocaml":
		if alias := d.aliases[head]; alias != "" {
			if d.unit.ancestor(i, "let_expression") > 0 {
				return "", false
			}
			return alias + "." + tail, true
		}
	}
	return target, true
}

func formImport(d *document, i int) {
	n := d.unit.nodes[i]
	switch d.unit.file.Lang {
	case "ocaml":
		if n.Kind != "module_binding" {
			return
		}
		body := d.unit.field(i, "body")
		if body > 0 && d.unit.nodes[body].Kind == "module_path" {
			if d.aliases == nil {
				d.aliases = map[string]string{}
			}
			d.aliases[d.unit.name(d.unit.first[i])] = d.unit.name(body)
		}
	case "clojure":
		if n.Kind != "vec_lit" || forms(d.unit).quoted(i) {
			return
		}
		elems := d.unit.children(i)
		if len(elems)%2 != 1 || d.unit.raw(d.unit.first[n.Parent]) != ":require" {
			return
		}
		module := d.unit.name(elems[0])
		for k := 1; k+1 < len(elems); k += 2 {
			switch v := elems[k+1]; d.unit.raw(elems[k]) {
			case ":as":
				bindNamed(d, i, -1, module, "", d.unit.name(v))
			case ":refer":
				if d.unit.nodes[v].Kind != "vec_lit" {
					continue
				}
				for _, name := range d.unit.children(v) {
					bindNamed(d, name, d.unit.word(name), module, d.unit.name(name), d.unit.name(name))
				}
			}
		}
	case "elixir":
		if n.Kind != "call" || forms(d.unit).quoted(i) {
			return
		}
		if d.unit.raw(d.unit.first[i]) == "import" {
			mod, pairs := forms(d.unit).elixirOnly(i)
			for _, p := range pairs {
				keyNode := d.unit.field(p, "key")
				name := strings.TrimSuffix(strings.TrimSpace(d.unit.raw(keyNode)), ":")
				bindNamed(d, p, keyNode, mod, name, name)
				key := symbol{d.scope[p], name}
				imp := d.links.imports[key]
				arity, err := strconv.Atoi(d.unit.raw(d.unit.field(p, "value")))
				imp.arity, imp.counted, imp.invalid = arity, true, imp.invalid || err != nil
				d.links.imports[key] = imp
			}
			return
		}
		if d.unit.raw(d.unit.first[i]) != "alias" {
			return
		}
		args := d.unit.next[d.unit.first[i]]
		if args == 0 || d.unit.first[args] == 0 {
			return
		}
		mod := d.unit.name(d.unit.first[args])
		alias := mod[strings.LastIndex(mod, ".")+1:]
		for j := args + 1; j < len(d.unit.nodes) && d.unit.nodes[j].Start < d.unit.nodes[i].End; j++ {
			if d.unit.nodes[j].Kind == "pair" && strings.TrimSpace(d.unit.raw(d.unit.field(j, "key"))) == "as:" {
				alias = d.unit.name(d.unit.field(j, "value"))
			}
		}
		bindNamed(d, i, -1, mod, "", alias)
	case "scheme":
		if n.Kind != "list" || forms(d.unit).quoted(i) || d.unit.first[i] == 0 || d.unit.raw(d.unit.first[i]) != "import" {
			return
		}
		for set := d.unit.next[d.unit.first[i]]; set != 0; set = d.unit.next[set] {
			if d.unit.nodes[set].Kind != "list" || d.unit.first[set] == 0 || d.unit.raw(d.unit.first[set]) != "only" {
				continue
			}
			lib := d.unit.next[d.unit.first[set]]
			mod := schemeLibraryName(d.unit, lib)
			for s := d.unit.next[lib]; mod != "" && s != 0; s = d.unit.next[s] {
				if d.unit.nodes[s].Kind == "symbol" {
					name := d.unit.name(s)
					bindNamed(d, s, s, mod, name, name)
				}
			}
		}
	case "commonlisp":
		if n.Kind != "list_lit" || forms(d.unit).quoted(i) || d.unit.first[i] == 0 || forms(d.unit).head(i) != "defpackage" {
			return
		}
		pkgName := d.unit.next[d.unit.first[i]]
		if pkgName == 0 {
			return
		}
		for opt := d.unit.next[pkgName]; opt != 0; opt = d.unit.next[opt] {
			if d.unit.nodes[opt].Kind != "list_lit" || d.unit.first[opt] == 0 {
				continue
			}
			if head, _ := lispDesignator(d.unit, d.unit.first[opt]); head != "import-from" {
				continue
			}
			pkgNode := d.unit.next[d.unit.first[opt]]
			mod, _ := lispDesignator(d.unit, pkgNode)
			for s := d.unit.next[pkgNode]; mod != "" && s != 0; s = d.unit.next[s] {
				name, leaf := lispDesignator(d.unit, s)
				bindNamed(d, s, leaf, mod, name, name)
			}
		}
	}
}

// elixirOnly returns the module an Elixir import names and the pairs it
// lists under only:. An import without that list brings every public
// function and lists none.
func (t formTree) elixirOnly(i int) (string, []int) {
	u := t.unit
	args := u.next[u.first[i]]
	if args == 0 || u.first[args] == 0 {
		return "", nil
	}
	var pairs []int
	for j := args + 1; j < len(u.nodes) && u.nodes[j].Start < u.nodes[i].End; j++ {
		if u.nodes[j].Kind != "pair" || strings.TrimSpace(u.raw(u.field(j, "key"))) != "only:" {
			continue
		}
		list := u.field(j, "value")
		if list < 0 || u.nodes[list].Kind != "list" {
			return "", nil
		}
		for kw := u.first[list]; kw != 0; kw = u.next[kw] {
			for p := u.first[kw]; p != 0; p = u.next[p] {
				if u.nodes[p].Kind == "pair" && u.field(p, "key") >= 0 {
					pairs = append(pairs, p)
				}
			}
		}
		break
	}
	return u.name(u.first[args]), pairs
}
