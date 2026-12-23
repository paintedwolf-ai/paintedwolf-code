package graph

import "strings"

// Forms with executable syntax also occur as data (quotation), binding
// heads or special forms. They must never become a call by spelling alone.
// Quotation depth tracks quasiquote/syntax-quote nesting (+1) and
// unquote/unquote-splicing (-1) from outermost ancestor to innermost; an
// ordinary quote at depth 0 makes everything beneath it inert data.
func (u *unit) quoted(i int) bool {
	var chain [32]int
	ancestors := chain[:0]
	for p := u.nodes[i].Parent; p > 0; p = u.nodes[p].Parent {
		ancestors = append(ancestors, p)
	}
	depth := 0
	for k := len(ancestors) - 1; k >= 0; k-- {
		p := ancestors[k]
		switch u.nodes[p].Kind {
		case "quote", "quote_lit", "quoting_lit", "quoted_expression", "quoted_symbol":
			if depth == 0 {
				return true
			}
		case "syn_quoting_lit", "syntax_quote_lit", "quasiquote", "quasisyntax":
			depth++
		case "unquote", "unquote_splicing", "unquoting_lit", "unquote_splicing_lit", "unsyntax", "unsyntax_splicing":
			if depth > 0 {
				depth--
			}
		case "list", "list_lit", "call":
			head := u.first[p]
			if head <= 0 {
				continue
			}
			switch u.name(head) {
			case "quote", "substitute", "expression":
				if depth == 0 {
					return true
				}
			case "quasiquote", "quasisyntax":
				depth++
			case "unquote", "unquote-splicing", "unsyntax", "unsyntax-splicing":
				if depth > 0 {
					depth--
				}
			}
		}
	}
	return depth > 0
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
	return has("labels letrec", u.formHead(form)) && u.first[i] != 0 && has("sym_lit symbol", u.nodes[u.first[i]].Kind)
}

// computedHead reports a list whose head is a list the language evaluates
// to the procedure it calls: any evaluated list in Clojure and Scheme, and a
// lambda expression in Common Lisp.
func (u *unit) computedHead(i int) bool {
	head := u.first[i]
	if !providers[u.file.Lang].call(u.nodes[head].Kind) || u.first[head] == 0 {
		return false
	}
	if u.file.Lang == "commonlisp" {
		// The grammar parses a lambda expression as a list holding a defun
		// whose header keyword is lambda.
		form := u.first[head]
		header := u.first[form]
		return u.nodes[form].Kind == "defun" && header != 0 && u.nodes[header].Kind == "defun_header" && u.first[header] != 0 && u.raw(u.first[header]) == "lambda"
	}
	return true
}

// formHead is the operator a list form names, spelled as the language
// compares it.
func (u *unit) formHead(list int) string {
	if u.first[list] == 0 {
		return ""
	}
	head := u.raw(u.first[list])
	if u.file.Lang == "commonlisp" {
		return strings.ToLower(head)
	}
	return head
}

type operandSpan struct {
	first, last     int
	elements        bool
	headSyntax      bool
	entryHeadSyntax bool
	entryFormals    bool
	allDescendant   bool
}

// syntaxOperands gives, for each standard form whose bindings, formals or
// clauses are lists but not calls, the operand ranges holding them and how
// deeply nested binding lists stay syntax while initializers and updates
// remain executable. A last operand of 0 extends to every later operand.
var syntaxOperands = map[string]map[string][]operandSpan{
	"scheme":     schemeOperands,
	"commonlisp": commonLispOperands,
}

var commonLispOperands = map[string][]operandSpan{
	"let":                 {{first: 1, last: 1, elements: true}},
	"let*":                {{first: 1, last: 1, elements: true}},
	"symbol-macrolet":     {{first: 1, last: 1, elements: true}},
	"flet":                {{first: 1, last: 1, elements: true, entryFormals: true}},
	"labels":              {{first: 1, last: 1, elements: true, entryFormals: true}},
	"macrolet":            {{first: 1, last: 1, elements: true, entryFormals: true}},
	"do":                  {{first: 1, last: 1, elements: true}, {first: 2, last: 2}},
	"do*":                 {{first: 1, last: 1, elements: true}, {first: 2, last: 2}},
	"dolist":              {{first: 1, last: 1}},
	"dotimes":             {{first: 1, last: 1}},
	"multiple-value-bind": {{first: 1, last: 1}},
	"destructuring-bind":  {{first: 1, last: 1, allDescendant: true}},
	"eval-when":           {{first: 1, last: 1}},
	"cond":                {{first: 1, last: 0}},
	"case":                {{first: 2, last: 0, headSyntax: true}},
	"ccase":               {{first: 2, last: 0, headSyntax: true}},
	"ecase":               {{first: 2, last: 0, headSyntax: true}},
	"typecase":            {{first: 2, last: 0, headSyntax: true}},
	"ctypecase":           {{first: 2, last: 0, headSyntax: true}},
	"etypecase":           {{first: 2, last: 0, headSyntax: true}},
	"declare":             {{first: 1, last: 0, allDescendant: true}},
	"defpackage":          {{first: 1, last: 0, allDescendant: true}},
}

var schemeOperands = map[string][]operandSpan{
	"define":             {{first: 1, last: 1, allDescendant: true}},
	"define-values":      {{first: 1, last: 1, allDescendant: true}},
	"define-record-type": {{first: 2, last: 2}, {first: 4, last: 0}},
	"define-library":     {{first: 1, last: 1, allDescendant: true}},
	"lambda":             {{first: 1, last: 1}},
	"case-lambda":        {{first: 1, last: 0, headSyntax: true}},
	"let":                {{first: 1, last: 1, elements: true}},
	"let*":               {{first: 1, last: 1, elements: true}},
	"letrec":             {{first: 1, last: 1, elements: true}},
	"letrec*":            {{first: 1, last: 1, elements: true}},
	"let-values":         {{first: 1, last: 1, elements: true, entryHeadSyntax: true}},
	"let*-values":        {{first: 1, last: 1, elements: true, entryHeadSyntax: true}},
	"let-syntax":         {{first: 1, last: 1, elements: true}},
	"letrec-syntax":      {{first: 1, last: 1, elements: true}},
	"parameterize":       {{first: 1, last: 1, elements: true}},
	"guard":              {{first: 1, last: 1, elements: true}},
	"do":                 {{first: 1, last: 1, elements: true}, {first: 2, last: 2}},
	"cond":               {{first: 1, last: 0}},
	"case":               {{first: 2, last: 0, headSyntax: true}},
	"syntax-rules":       {{first: 1, last: 0, allDescendant: true}},
	"import":             {{first: 1, last: 0, allDescendant: true}},
	"export":             {{first: 1, last: 0, allDescendant: true}},
	"cond-expand":        {{first: 1, last: 0, headSyntax: true}},
}

// formSyntax reports a list that an enclosing standard form reads as
// syntax rather than evaluating.
func (u *unit) formSyntax(i int) bool {
	if _, ok := u.syntaxOperand(i); ok {
		return true
	}
	if p := u.nodes[i].Parent; p > 0 {
		if span, ok := u.syntaxOperand(p); ok && span.elements {
			return true
		}
		// A lambda list and its optional or keyword parameters are syntax.
		// Their default values are evaluated.
		if u.lambdaList(i) || u.lambdaList(p) {
			return true
		}
	}
	for cur, a := i, u.nodes[i].Parent; a > 0; cur, a = a, u.nodes[a].Parent {
		if span, ok := u.syntaxOperand(a); ok {
			if span.allDescendant || span.headSyntax && u.first[a] == cur {
				return true
			}
		}
		if gp := u.nodes[a].Parent; gp > 0 {
			if span, ok := u.syntaxOperand(gp); ok && span.entryHeadSyntax && u.first[a] == cur {
				return true
			}
		}
	}
	return false
}

// syntaxOperand reports whether i is an operand its enclosing standard form
// reads as syntax, along with that operand's nesting rule. A named let's
// bindings follow its name.
func (u *unit) syntaxOperand(i int) (operandSpan, bool) {
	p := u.nodes[i].Parent
	if p <= 0 || u.first[p] == 0 || u.first[p] == i {
		return operandSpan{}, false
	}
	head := u.first[p]
	spans, ok := syntaxOperands[u.file.Lang][u.formHead(p)]
	if !ok {
		return operandSpan{}, false
	}
	k := 0
	for c := u.next[head]; c != 0; c = u.next[c] {
		k++
		if c == i {
			break
		}
	}
	if operand := u.next[head]; u.file.Lang == "scheme" && u.raw(head) == "let" && u.nodes[operand].Kind == "symbol" {
		k--
	}
	for _, span := range spans {
		if k >= span.first && (span.last == 0 || k <= span.last) {
			return span, true
		}
	}
	return operandSpan{}, false
}

// lambdaList reports the parameter list of a Common Lisp definition or of a
// local function binding.
func (u *unit) lambdaList(i int) bool {
	p := u.nodes[i].Parent
	if u.file.Lang != "commonlisp" || p <= 0 {
		return false
	}
	if u.nodes[p].Kind == "defun_header" {
		return true
	}
	if u.first[p] == 0 || u.next[u.first[p]] != i {
		return false
	}
	span, ok := u.syntaxOperand(u.nodes[p].Parent)
	return ok && span.entryFormals
}

// lispLocalFunction reports a site inside the scope of a local function or
// macro binding that hides every outer function of that name. A flet or
// macrolet binding is not visible to the bindings beside it.
func (u *unit) lispLocalFunction(site int, name string) bool {
	for cur, p := site, u.nodes[site].Parent; p > 0; cur, p = p, u.nodes[p].Parent {
		if u.nodes[p].Kind != "list_lit" || u.first[p] == 0 || !has("flet macrolet", u.formHead(p)) {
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
		if first == 0 || u.quoted(i) || u.recursiveBinding(i) || u.formSyntax(i) {
			return false
		}
		if !has("symbol sym_lit", u.nodes[first].Kind) {
			return u.computedHead(i)
		}
		if specialForm(u.file.Lang, u.formHead(i)) {
			return false
		}
	case "r":
		if u.quoted(i) || first > 0 && specialForm(u.file.Lang, u.raw(first)) {
			return false
		}
	case "elixir":
		if first == 0 || u.quoted(i) || specialForm(u.file.Lang, u.raw(first)) {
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
					bindNamed(d, name, d.unit.word(name), module, d.unit.name(name), d.unit.name(name))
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
				keyNode := d.unit.field(p, "key")
				name := strings.TrimSuffix(strings.TrimSpace(d.unit.raw(keyNode)), ":")
				bindNamed(d, p, keyNode, mod, name, name)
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
	case "scheme":
		if n.Kind != "list" || d.unit.quoted(i) || d.unit.first[i] == 0 || d.unit.raw(d.unit.first[i]) != "import" {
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
		if n.Kind != "list_lit" || d.unit.quoted(i) || d.unit.first[i] == 0 || d.unit.formHead(i) != "defpackage" {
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
