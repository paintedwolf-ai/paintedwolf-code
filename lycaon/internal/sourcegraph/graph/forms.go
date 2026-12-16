package graph

import "strings"

// Forms with executable syntax also occur as data (quotation), binding
// heads or special forms. They must never become a call by spelling alone.
func (u *unit) quoted(i int) bool {
	for p := u.nodes[i].Parent; p > 0; p = u.nodes[p].Parent {
		switch u.nodes[p].Kind {
		case "quote", "quote_lit", "quoting_lit", "syntax_quote_lit", "quoted_expression", "quasiquote", "quoted_symbol":
			return true
		case "list", "list_lit", "call":
			if head := u.first[p]; head > 0 && has("quote quasiquote substitute expression", u.name(head)) {
				return true
			}
		}
	}
	return false
}

func (u *unit) recursiveBinding(i int) bool {
	n := u.nodes[i]
	if n.Parent <= 0 || !has("list list_lit", n.Kind) {
		return false
	}
	form := u.nodes[n.Parent].Parent
	if form <= 0 || u.first[form] == 0 || u.next[u.first[form]] != n.Parent {
		return false
	}
	return has("labels letrec", u.raw(u.first[form])) && u.first[i] != 0 && has("sym_lit symbol", u.nodes[u.first[i]].Kind)
}

func (u *unit) formSite(i int) bool {
	n := u.nodes[i]
	first := u.first[i]
	switch u.file.Lang {
	case "bash":
		// The pinned grammar sometimes nests literal (( n )) arithmetic
		// inside two subshells with a spurious command node. Parentheses
		// separated by whitespace instead invoke an actual subshell.
		if n.Parent > 0 && u.nodes[n.Parent].Kind == "subshell" {
			outer := u.nodes[n.Parent].Parent
			if outer > 0 && u.nodes[outer].Kind == "subshell" {
				raw := u.raw(outer)
				if strings.HasPrefix(raw, "((") && strings.HasSuffix(raw, "))") && len(raw) >= 4 && strings.TrimSpace(raw[2:len(raw)-2]) == u.raw(i) && strings.Trim(u.raw(i), "0123456789") == "" {
					return false
				}
			}
		}
	case "julia":
		if n.Parent >= 0 && u.nodes[n.Parent].Kind == "assignment" && u.first[n.Parent] == i {
			return false
		}
	case "clojure", "commonlisp", "scheme":
		if first == 0 || !has("symbol sym_lit", u.nodes[first].Kind) || u.quoted(i) || u.recursiveBinding(i) {
			return false
		}
		if has("ns def defn defun labels letrec quote lambda", u.raw(first)) {
			return false
		}
		if p := n.Parent; p > 0 && u.recursiveBinding(p) && u.next[u.first[p]] == i && u.file.Lang == "commonlisp" {
			return false
		}
	case "r":
		if u.quoted(i) || first > 0 && has("quote substitute expression", u.raw(first)) {
			return false
		}
	case "elixir":
		if first == 0 || u.quoted(i) || has("def defp defmodule alias import quote", u.raw(first)) {
			return false
		}
		if p := n.Parent; p > 0 && u.nodes[p].Kind == "arguments" && u.first[p] == i {
			parent := u.nodes[p].Parent
			if parent > 0 && has("def defp", u.raw(u.first[parent])) {
				return false
			}
		}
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
	return true
}

func (d *document) formDefinition(i int, tag Declaration) (Declaration, bool) {
	n := d.unit.nodes[i]
	switch d.unit.file.Lang {
	case "commonlisp", "scheme":
		if d.unit.recursiveBinding(i) && !d.unit.quoted(i) {
			return Declaration{Name: d.unit.name(d.unit.first[i]), Kind: "function"}, true
		}
	case "clojure":
		if n.Kind == "list_lit" && (d.unit.quoted(i) || d.unit.raw(d.unit.first[i]) == "ns") {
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

func (d *document) formImport(i int) {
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
		if n.Kind != "vec_lit" || d.unit.quoted(i) {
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
				d.bind(i, module, "", d.unit.name(v))
			case ":refer":
				if d.unit.nodes[v].Kind != "vec_lit" {
					continue
				}
				for _, name := range d.unit.children(v) {
					d.bind(name, module, d.unit.name(name), d.unit.name(name))
				}
			}
		}
	case "elixir":
		if n.Kind != "call" || d.unit.quoted(i) {
			return
		}
		if d.unit.raw(d.unit.first[i]) == "import" {
			mod, pairs := d.unit.elixirOnly(i)
			for _, p := range pairs {
				name := strings.TrimSuffix(strings.TrimSpace(d.unit.raw(d.unit.field(p, "key"))), ":")
				d.bind(p, mod, name, name)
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
		d.bind(i, mod, "", alias)
	}
}

// elixirOnly returns the module an Elixir import names and the pairs it
// lists under only:. An import without that list brings every public
// function and lists none.
func (u *unit) elixirOnly(i int) (string, []int) {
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
