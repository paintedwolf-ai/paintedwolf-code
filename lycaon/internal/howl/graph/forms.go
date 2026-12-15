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
		if first == 0 || u.quoted(i) || has("def defp defmodule alias quote", u.raw(first)) {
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
	}
	return true
}

func (d *document) formDefinition(i int, tag Declaration) (Declaration, bool) {
	n := d.nodes[i]
	switch d.file.Lang {
	case "commonlisp", "scheme":
		if d.recursiveBinding(i) && !d.quoted(i) {
			return Declaration{Name: d.name(d.first[i]), Kind: "function"}, true
		}
	case "clojure":
		if n.Kind == "list_lit" && (d.quoted(i) || d.raw(d.first[i]) == "ns") {
			return Declaration{}, false
		}
	case "r":
		if n.Kind == "function_definition" && n.Parent > 0 && d.nodes[n.Parent].Kind == "binary_operator" && d.definitions[n.Parent].kind == "function" {
			return Declaration{}, false
		}
	case "jsonnet":
		if n.Kind == "bind" {
			key := d.field(i, "function")
			if key < 0 {
				return Declaration{}, false
			}
			return Declaration{Name: d.name(key), Kind: "function"}, true
		}
	case "julia":
		// A short function definition may contain calls on both sides.
		// Only the left-hand call supplies the declaration name.
		if head := d.first[i]; n.Kind == "assignment" && head > 0 && d.nodes[head].Kind == "call_expression" {
			if name := d.first[head]; name > 0 && d.nodes[name].Kind == "identifier" {
				return Declaration{Name: d.name(name), Kind: "function"}, true
			}
		}
	case "ocaml":
		if n.Kind == "let_binding" && d.nodes[n.Parent].Kind == "value_definition" && d.definitions[n.Parent].kind == "function" && d.first[n.Parent] == i {
			return Declaration{}, false
		}
		if n.Kind == "value_definition" {
			if inner := d.first[i]; inner > 0 && d.nodes[inner].Kind == "let_binding" && d.next[inner] == 0 {
				pat := d.field(inner, "pattern")
				if pat > 0 && d.nodes[pat].Kind == "value_name" && d.next[pat] > 0 && d.nodes[d.next[pat]].Kind == "parameter" {
					return Declaration{Name: d.name(pat), Kind: "function"}, true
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
	if d.file.Lang == "clojure" {
		return strings.ReplaceAll(target, "/", "."), true
	}
	head, tail, qualified := strings.Cut(target, ".")
	if !qualified {
		return target, true
	}
	switch d.file.Lang {
	case "perl":
		if d.packageName != head {
			return "", false
		}
		return tail, true
	case "ocaml":
		if alias := d.aliases[head]; alias != "" {
			if d.ancestor(i, "let_expression") > 0 {
				return "", false
			}
			return alias + "." + tail, true
		}
	}
	return target, true
}

func (d *document) formImport(i int) {
	n := d.nodes[i]
	switch d.file.Lang {
	case "ocaml":
		if n.Kind != "module_binding" {
			return
		}
		body := d.field(i, "body")
		if body > 0 && d.nodes[body].Kind == "module_path" {
			if d.aliases == nil {
				d.aliases = map[string]string{}
			}
			d.aliases[d.name(d.first[i])] = d.name(body)
		}
	case "clojure":
		if n.Kind != "vec_lit" || d.quoted(i) {
			return
		}
		elems := d.children(i)
		if len(elems) == 3 && d.raw(elems[1]) == ":as" && d.raw(d.first[n.Parent]) == ":require" {
			d.bind(i, d.name(elems[0]), "", d.name(elems[2]))
		}
	case "elixir":
		if n.Kind != "call" || d.raw(d.first[i]) != "alias" || d.quoted(i) {
			return
		}
		args := d.next[d.first[i]]
		if args == 0 || d.first[args] == 0 {
			return
		}
		mod := d.name(d.first[args])
		alias := mod[strings.LastIndex(mod, ".")+1:]
		for j := args + 1; j < len(d.nodes) && d.nodes[j].Start < d.nodes[i].End; j++ {
			if d.nodes[j].Kind == "pair" && strings.TrimSpace(d.raw(d.field(j, "key"))) == "as:" {
				alias = d.name(d.field(j, "value"))
			}
		}
		d.bind(i, mod, "", alias)
	}
}
