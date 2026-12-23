package graph

import "strings"

// A restricted provider can prove a complete, closed set of direct calls
// without claiming completeness for a program using its dynamic features.
// Every admitted leaf is accounted for by an enclosing declaration, call,
// built-in type, literal or structural separator. New kinds fail closed.
func (d descriptor) direct() bool {
	return d.scope == specialized && d.construct != "range_selector"
}

func (d *document) directScope() (bool, bool) {
	if !d.provider.direct() {
		return false, false
	}
	names := map[int]bool{}
	count := 0
	for _, b := range d.definitions {
		switch b.kind {
		case "module", "class":
			if b.index > 0 {
				j := d.unit.field(b.index, "name")
				names[j] = true
				names[d.unit.word(j)] = true
				if j > 0 && d.unit.nodes[j].Kind == "module_identity" {
					names[d.unit.field(j, "module")] = true
				}
			}
		case "tag":
			if d.unit.file.Lang != "vue" {
				return false, false
			}
		case "function":
			count++
			name := d.unit.declarationName(b.index)
			if name <= 0 || d.unit.raw(name) != b.name || !identifier(b.name) {
				return false, false
			}
			names[name] = true
			if has("java c_sharp apex groovy", d.unit.file.Lang) && !d.decls[b.index].static {
				return false, false
			}
			if d.unit.file.Lang == "lua" && !strings.HasPrefix(d.unit.raw(b.index), "local function") {
				return false, false
			}
		default:
			return false, false
		}
	}
	if count == 0 {
		return false, false
	}
	direct := true
	for i := range d.unit.nodes {
		if d.callSite(i) {
			name := d.unit.callName(i)
			if name <= 0 || !identifier(d.unit.raw(name)) || d.unit.raw(name) != d.unit.target(i) {
				if unboundImportLeaf(d.unit, i) {
					direct = false
					continue
				}
				return false, false
			}
			names[name] = true
		}
	}
	for i, n := range d.unit.nodes {
		if d.unit.first[i] != 0 {
			continue
		}
		if d.unit.directLeaf(i) || directImportLeaf(d.unit, i) {
			continue
		}
		if names[i] || has("numerical_address int number_literal number integer integer_literal decimal_integer_literal float num_literal int_literal decimal_lit", n.Kind) {
			continue
		}
		if has("operator", n.Kind) && has("<- =", d.unit.raw(i)) {
			continue
		}
		if has("static modifier modifiers storage_class_specifier visibility visibility_modifier state_mutability primitive_type builtintype integral_type type_identifier predefined_type type_specifier php_tag", n.Kind) && has("static public private internal pure int uint Integer Int u64 <?php <?hh", d.unit.raw(i)) {
			continue
		}
		if has("parameters parameter_list formal_parameters formal_parameter_list function_value_parameters function_parameters arguments argument_list value_arguments arg_list stub_expression params args", n.Kind) && strings.TrimSpace(d.unit.raw(i)) == "()" {
			continue
		}
		if has("command_name dotted_identifier name_access_chain expression qualified_identifier function", n.Kind) && names[n.Parent] {
			continue
		}
		if d.unit.file.Lang == "bash" && n.Kind == "null_command" || strings.TrimSpace(d.unit.raw(i)) == "" {
			continue
		}
		if unboundImportLeaf(d.unit, i) {
			direct = false
			continue
		}
		return false, false
	}
	return direct, true
}

// Some grammars wrap the terminal in a command_name or name_access_chain.
func (u *unit) word(i int) int {
	for i > 0 && u.first[i] > 0 && u.next[u.first[i]] == 0 && u.nodes[u.first[i]].Start == u.nodes[i].Start && u.nodes[u.first[i]].End == u.nodes[i].End {
		i = u.first[i]
	}
	return i
}

func (u *unit) callName(i int) int {
	if u.file.Lang == "dart" && u.nodes[i].Kind == "selector" && u.nodes[i].Parent >= 0 {
		return u.first[u.nodes[i].Parent]
	}
	j := u.field(i, "function", "name", "command", "callee", "method", "target", "command_name")
	if j < 0 {
		j = u.first[i]
	}
	return u.word(j)
}

func (u *unit) functionBody(i int) int {
	if u.file.Lang == "dart" && u.next[i] > 0 && u.nodes[u.next[i]].Kind == "function_body" {
		return u.next[i]
	}
	switch u.file.Lang {
	case "ocaml":
		if u.nodes[i].Kind == "value_definition" && u.first[i] > 0 {
			return u.field(u.first[i], "body")
		}

	case "julia", "commonlisp", "clojure", "scheme":
		for j := u.first[i]; j > 0; j = u.next[j] {
			if u.next[j] == 0 {
				if u.file.Lang == "scheme" && u.nodes[j].Kind == "list" && u.raw(u.first[j]) == "lambda" {
					for c := u.first[j]; c != 0; c = u.next[c] {
						if u.next[c] == 0 {
							return c
						}
					}
				}
				return j
			}
		}
	case "elixir":
		for c := i + 1; c < len(u.nodes) && u.nodes[c].Start < u.nodes[i].End; c++ {
			if u.nodes[c].Kind == "pair" && strings.TrimSpace(u.raw(u.field(c, "key"))) == "do:" {
				return u.field(c, "value")
			}
		}
	}
	if u.file.Lang == "r" {
		i = u.field(i, "rhs")
		if i < 0 {
			return -1
		}
	}
	if body := u.field(i, "body"); body > 0 {
		return body
	}
	for j := u.first[i]; j > 0; j = u.next[j] {
		if has("block script_block function_body body", u.nodes[j].Kind) {
			return j
		}
	}
	return -1
}

func (u *unit) directLeaf(i int) bool {
	n := u.nodes[i]
	switch u.file.Lang {
	case "vue":
		return n.Kind == "tag_name" && u.raw(i) == "script" || n.Kind == "attribute_name" && u.raw(i) == "setup"
	case "jsonnet":
		return n.Kind == "local"
	case "clojure", "commonlisp", "scheme":
		return has("list list_lit vec_lit", n.Kind) && has("() []", u.raw(i)) ||
			has("symbol sym_name sym_lit", n.Kind) && has("labels letrec defn lambda define", u.raw(i)) || n.Kind == "num_lit"
	case "ocaml":
		return n.Kind == "unit" && u.raw(i) == "()"
	case "elixir":
		return n.Kind == "identifier" && has("defmodule def defp", u.raw(i)) || n.Kind == "alias" || n.Kind == "keyword" && strings.TrimSpace(u.raw(i)) == "do:"
	case "move":
		if !has("u8 u16 u32 u64 u128 u256 bool address signer", u.raw(i)) {
			return false
		}
		return n.Kind == "primitive_type" || n.Kind == "identifier" && u.ancestor(i, "apply_type") > 0
	case "ql":
		return n.Kind == "predicate" || n.Kind == "compop" && u.raw(i) == "=" || n.Kind == "call_body" && u.raw(i) == "()"
	}
	return false
}

func withinNode(u *unit, i, root int) bool {
	if root <= 0 {
		return false
	}
	for p := i; p > 0; p = u.nodes[p].Parent {
		if p == root {
			return true
		}
	}
	return false
}

func directImportLeaf(u *unit, i int) bool {
	switch u.file.Lang {
	case "dart":
		return directDartImportLeaf(u, i)
	case "clojure":
		return directClojureImportLeaf(u, i)
	case "elixir":
		return directElixirImportLeaf(u, i)
	case "java":
		return directJavaImportLeaf(u, i)
	case "kotlin":
		return directKotlinImportLeaf(u, i)
	case "php":
		return directPHPImportLeaf(u, i)
	case "scala":
		return directScalaImportLeaf(u, i)
	case "groovy":
		return directGroovyImportLeaf(u, i)
	case "cpp":
		return directCPPImportLeaf(u, i)
	case "swift":
		return directSwiftImportLeaf(u, i)
	case "julia":
		return directJuliaImportLeaf(u, i)
	case "perl":
		return directPerlImportLeaf(u, i)
	case "solidity":
		return directSolidityImportLeaf(u, i)
	case "move":
		return directMoveImportLeaf(u, i)
	case "hack":
		return directHackImportLeaf(u, i)
	case "scheme":
		return directSchemeLeaf(u, i)
	case "commonlisp":
		return directCommonLispLeaf(u, i)
	}
	return false
}

func directDartImportLeaf(u *unit, i int) bool {
	imp := u.ancestor(i, "import_specification")
	if imp <= 0 {
		return false
	}
	children := u.children(imp)
	if len(children) != 2 {
		return false
	}
	comb := children[1]
	if u.nodes[comb].Kind != "combinator" {
		return false
	}
	fields := strings.Fields(strings.TrimSpace(u.raw(comb)))
	if len(fields) < 2 || fields[0] != "show" {
		return false
	}
	for c := u.first[comb]; c != 0; c = u.next[c] {
		if u.nodes[c].Kind != "identifier" {
			return false
		}
	}
	return true
}

func directClojureImportLeaf(u *unit, i int) bool {
	var ns int
	for p := u.nodes[i].Parent; p > 0; p = u.nodes[p].Parent {
		if u.nodes[p].Kind == "list_lit" && u.nodes[p].Parent == 0 && u.first[p] != 0 && u.raw(u.first[p]) == "ns" {
			ns = p
			break
		}
	}
	if ns == 0 {
		return false
	}
	name := u.next[u.first[ns]]
	if name == 0 || u.nodes[name].Kind != "sym_lit" {
		return false
	}
	for clause := u.next[name]; clause != 0; clause = u.next[clause] {
		if u.nodes[clause].Kind != "list_lit" || u.first[clause] == 0 || u.raw(u.first[clause]) != ":require" {
			return false
		}
		for spec := u.next[u.first[clause]]; spec != 0; spec = u.next[spec] {
			if u.nodes[spec].Kind != "vec_lit" {
				return false
			}
			elems := u.children(spec)
			if len(elems) != 3 || u.nodes[elems[0]].Kind != "sym_lit" || u.raw(elems[1]) != ":refer" || u.nodes[elems[2]].Kind != "vec_lit" {
				return false
			}
			for s := u.first[elems[2]]; s != 0; s = u.next[s] {
				if u.nodes[s].Kind != "sym_lit" {
					return false
				}
			}
		}
	}
	return true
}

func directElixirImportLeaf(u *unit, i int) bool {
	var imp int
	for p := u.nodes[i].Parent; p > 0; p = u.nodes[p].Parent {
		if u.nodes[p].Kind == "call" && u.first[p] != 0 && u.raw(u.first[p]) == "import" {
			imp = p
			break
		}
	}
	if imp == 0 {
		return false
	}
	args := u.next[u.first[imp]]
	if args == 0 || u.next[args] != 0 || u.nodes[args].Kind != "arguments" {
		return false
	}
	elems := u.children(args)
	if len(elems) != 2 || u.nodes[elems[0]].Kind != "alias" || u.nodes[elems[1]].Kind != "keywords" {
		return false
	}
	opts := u.children(elems[1])
	if len(opts) != 1 || u.nodes[opts[0]].Kind != "pair" || strings.TrimSpace(u.raw(u.field(opts[0], "key"))) != "only:" {
		return false
	}
	list := u.field(opts[0], "value")
	if list <= 0 || u.nodes[list].Kind != "list" {
		return false
	}
	kw := u.first[list]
	if kw == 0 || u.next[kw] != 0 || u.nodes[kw].Kind != "keywords" || u.first[kw] == 0 {
		return false
	}
	for pair := u.first[kw]; pair != 0; pair = u.next[pair] {
		if u.nodes[pair].Kind != "pair" {
			return false
		}
		k, v := u.field(pair, "key"), u.field(pair, "value")
		if k <= 0 || v <= 0 || u.nodes[k].Kind != "keyword" || u.nodes[v].Kind != "integer" {
			return false
		}
	}
	return true
}

func directJavaImportLeaf(u *unit, i int) bool {
	if u.nodes[i].Kind == "modifiers" {
		ok := true
		for w := range strings.FieldsSeq(u.raw(i)) {
			ok = ok && has("public private protected static final", w)
		}
		if ok {
			return true
		}
	}
	if pkg := u.ancestor(i, "package_declaration"); pkg > 0 {
		for c := u.first[pkg]; c != 0; c = u.next[c] {
			if has("identifier scoped_identifier", u.nodes[c].Kind) && withinNode(u, i, c) {
				return true
			}
		}
		return false
	}
	imp := u.ancestor(i, "import_declaration")
	if imp <= 0 {
		return false
	}
	fields := strings.Fields(strings.TrimSpace(u.raw(imp)))
	if len(fields) < 3 || fields[0] != "import" || fields[1] != "static" {
		return false
	}
	for c := u.first[imp]; c != 0; c = u.next[c] {
		if !has("identifier scoped_identifier", u.nodes[c].Kind) {
			return false
		}
	}
	return true
}

func directKotlinImportLeaf(u *unit, i int) bool {
	if pkg := u.ancestor(i, "package_header"); pkg > 0 {
		for c := u.first[pkg]; c != 0; c = u.next[c] {
			if u.nodes[c].Kind == "identifier" && withinNode(u, i, c) {
				return true
			}
		}
		return false
	}
	imp := u.ancestor(i, "import_header")
	if imp <= 0 {
		return false
	}
	for c := u.first[imp]; c != 0; c = u.next[c] {
		if u.nodes[c].Kind != "identifier" {
			return false
		}
	}
	return u.first[imp] != 0
}

func directPHPImportLeaf(u *unit, i int) bool {
	if ns := u.ancestor(i, "namespace_definition"); ns > 0 {
		return withinNode(u, i, u.field(ns, "name"))
	}
	imp := u.ancestor(i, "namespace_use_declaration")
	if imp <= 0 {
		return false
	}
	fields := strings.Fields(strings.TrimSpace(u.raw(imp)))
	if len(fields) < 3 || fields[0] != "use" || fields[1] != "function" {
		return false
	}
	clauses := 0
	for c := u.first[imp]; c != 0; c = u.next[c] {
		if u.nodes[c].Kind == "function" || u.raw(c) == "function" {
			continue
		}
		if u.nodes[c].Kind != "namespace_use_clause" || u.field(c, "alias") >= 0 {
			return false
		}
		clauses++
	}
	return clauses > 0
}

func directScalaImportLeaf(u *unit, i int) bool {
	if pkg := u.ancestor(i, "package_clause"); pkg > 0 {
		return withinNode(u, i, u.field(pkg, "name"))
	}
	imp := u.ancestor(i, "import_declaration")
	if imp <= 0 {
		return false
	}
	selectors := 0
	for c := u.first[imp]; c != 0; c = u.next[c] {
		if u.nodes[c].Field == "path" {
			continue
		}
		if u.nodes[c].Kind != "namespace_selectors" {
			return false
		}
		selectors++
		for s := u.first[c]; s != 0; s = u.next[s] {
			if u.nodes[s].Kind != "identifier" {
				return false
			}
		}
	}
	return selectors == 1
}

func directGroovyImportLeaf(u *unit, i int) bool {
	if pkg := u.ancestor(i, "groovy_package"); pkg > 0 {
		for c := u.first[pkg]; c != 0; c = u.next[c] {
			if has("qualified_name identifier", u.nodes[c].Kind) && withinNode(u, i, c) {
				return true
			}
		}
		return false
	}
	imp := u.ancestor(i, "groovy_import")
	if imp <= 0 {
		return false
	}
	hasStatic, hasImport := false, false
	for c := u.first[imp]; c != 0; c = u.next[c] {
		switch {
		case u.nodes[c].Kind == "modifier" && u.raw(c) == "static":
			hasStatic = true
		case u.nodes[c].Field == "import" && u.nodes[c].Kind == "qualified_name":
			hasImport = true
		default:
			return false
		}
	}
	return hasStatic && hasImport && !strings.Contains(u.raw(imp), "*")
}

func directCPPImportLeaf(u *unit, i int) bool {
	use := u.ancestor(i, "using_declaration")
	if use <= 0 || u.first[use] == 0 || u.next[u.first[use]] != 0 {
		return false
	}
	q := u.first[use]
	if u.nodes[q].Kind != "qualified_identifier" {
		return false
	}
	return u.field(q, "scope") > 0 && u.field(q, "name") > 0 && u.nodes[u.field(q, "name")].Kind == "identifier"
}

func directSwiftImportLeaf(u *unit, i int) bool {
	imp := u.ancestor(i, "import_declaration")
	if imp <= 0 {
		return false
	}
	fields := strings.Fields(strings.TrimSpace(u.raw(imp)))
	if len(fields) != 3 || fields[0] != "import" || !has("func class struct enum protocol typealias var let", fields[1]) {
		return false
	}
	ident := u.first[imp]
	if ident == 0 || u.next[ident] != 0 || u.nodes[ident].Kind != "identifier" {
		return false
	}
	parts := u.children(ident)
	if len(parts) < 2 {
		return false
	}
	for _, p := range parts {
		if u.nodes[p].Kind != "simple_identifier" {
			return false
		}
	}
	return true
}

func directJuliaImportLeaf(u *unit, i int) bool {
	use := u.ancestor(i, "using_statement")
	if use <= 0 || u.first[use] == 0 || u.next[u.first[use]] != 0 {
		return false
	}
	sel := u.first[use]
	if u.nodes[sel].Kind != "selected_import" || u.first[sel] == 0 || u.nodes[u.first[sel]].Kind != "import_path" {
		return false
	}
	items := 0
	for c := u.next[u.first[sel]]; c != 0; c = u.next[c] {
		switch u.nodes[c].Kind {
		case "identifier":
			items++
		case "import_alias":
			orig := u.first[c]
			if orig == 0 || u.next[orig] == 0 || u.next[u.next[orig]] != 0 {
				return false
			}
			items++
		default:
			return false
		}
	}
	return items > 0
}

func directPerlImportLeaf(u *unit, i int) bool {
	if pkg := u.ancestor(i, "package_statement"); pkg > 0 {
		return withinNode(u, i, u.field(pkg, "name"))
	}
	use := u.ancestor(i, "use_statement")
	if use <= 0 {
		return false
	}
	elems := u.children(use)
	if len(elems) != 2 || u.nodes[elems[0]].Field != "module" || u.nodes[elems[1]].Kind != "quoted_word_list" {
		return false
	}
	content := u.field(elems[1], "content")
	if content <= 0 {
		return false
	}
	words := strings.Fields(u.raw(content))
	if len(words) == 0 {
		return false
	}
	for _, w := range words {
		if !identifier(w) {
			return false
		}
	}
	return true
}

func directSolidityImportLeaf(u *unit, i int) bool {
	if pragma := u.ancestor(i, "pragma_directive"); pragma > 0 {
		return u.first[pragma] != 0 && u.nodes[u.first[pragma]].Kind == "solidity_pragma_token"
	}
	imp := u.ancestor(i, "import_directive")
	if imp <= 0 {
		return false
	}
	hasSource, hasName := false, false
	for c := u.first[imp]; c != 0; c = u.next[c] {
		switch u.nodes[c].Field {
		case "source":
			hasSource = true
		case "import_name":
			hasName = true
		case "alias":
		default:
			return false
		}
	}
	return hasSource && hasName
}

func directMoveImportLeaf(u *unit, i int) bool {
	use := u.ancestor(i, "use_declaration")
	if use <= 0 || u.first[use] == 0 || u.next[u.first[use]] != 0 {
		return false
	}
	body := u.first[use]
	if !has("use_module_member use_module_members", u.nodes[body].Kind) {
		return false
	}
	mod := u.first[body]
	if mod == 0 || u.nodes[mod].Kind != "module_identity" {
		return false
	}
	members := 0
	for c := u.next[mod]; c != 0; c = u.next[c] {
		if u.nodes[c].Kind != "use_member" {
			return false
		}
		members++
	}
	return members > 0
}

func directHackImportLeaf(u *unit, i int) bool {
	if ns := u.ancestor(i, "namespace_declaration"); ns > 0 {
		return withinNode(u, i, u.field(ns, "name"))
	}
	use := u.ancestor(i, "use_statement")
	if use <= 0 {
		return false
	}
	stmtFunc := false
	clauses := 0
	for c := u.first[use]; c != 0; c = u.next[c] {
		switch u.nodes[c].Kind {
		case "use_type":
			if u.raw(c) != "function" {
				return false
			}
			stmtFunc = true
		case "use_clause":
			clauseFunc := stmtFunc
			hasQ := false
			for sub := u.first[c]; sub != 0; sub = u.next[sub] {
				switch u.nodes[sub].Kind {
				case "use_type":
					if u.raw(sub) != "function" {
						return false
					}
					clauseFunc = true
				case "qualified_identifier":
					hasQ = true
				default:
					if u.nodes[sub].Field != "alias" {
						return false
					}
				}
			}
			if !clauseFunc || !hasQ {
				return false
			}
			clauses++
		default:
			return false
		}
	}
	return clauses > 0
}

func directSchemeLeaf(u *unit, i int) bool {
	p := u.nodes[i].Parent
	if p <= 0 || u.nodes[p].Kind != "list" || u.first[p] == 0 {
		return false
	}
	head := u.raw(u.first[p])
	if i == u.first[p] {
		switch head {
		case "define-library":
			return u.nodes[p].Parent == 0
		case "begin":
			gp := u.nodes[p].Parent
			return gp > 0 && u.first[gp] != 0 && u.raw(u.first[gp]) == "define-library"
		case "define":
			return u.nodes[p].Parent == 0 || (u.nodes[p].Parent > 0 && u.first[u.nodes[p].Parent] != 0 && u.raw(u.first[u.nodes[p].Parent]) == "begin")
		case "import":
			return u.nodes[p].Parent == 0 && validSchemeOnlyImport(u, p)
		}
	}
	if head == "export" {
		gp := u.nodes[p].Parent
		if gp <= 0 || u.first[gp] == 0 || u.raw(u.first[gp]) != "define-library" {
			return false
		}
		for c := u.next[u.first[p]]; c != 0; c = u.next[c] {
			if u.nodes[c].Kind != "symbol" {
				return false
			}
		}
		return u.next[u.first[p]] != 0
	}
	if gp := u.nodes[p].Parent; gp > 0 && u.first[gp] != 0 && u.raw(u.first[gp]) == "define-library" && u.next[u.first[gp]] == p {
		return u.nodes[i].Kind == "symbol"
	}
	for anc := p; anc > 0; anc = u.nodes[anc].Parent {
		if u.nodes[anc].Kind == "list" && u.nodes[anc].Parent == 0 && u.first[anc] != 0 && u.raw(u.first[anc]) == "import" {
			return validSchemeOnlyImport(u, anc)
		}
	}
	return false
}

func validSchemeOnlyImport(u *unit, imp int) bool {
	sets := 0
	for set := u.next[u.first[imp]]; set != 0; set = u.next[set] {
		if u.nodes[set].Kind != "list" || u.first[set] == 0 || u.raw(u.first[set]) != "only" {
			return false
		}
		lib := u.next[u.first[set]]
		if lib == 0 || u.nodes[lib].Kind != "list" || u.first[lib] == 0 {
			return false
		}
		for s := u.first[lib]; s != 0; s = u.next[s] {
			if u.nodes[s].Kind != "symbol" {
				return false
			}
		}
		syms := 0
		for s := u.next[lib]; s != 0; s = u.next[s] {
			if u.nodes[s].Kind != "symbol" {
				return false
			}
			syms++
		}
		if syms == 0 {
			return false
		}
		sets++
	}
	return sets > 0
}

func directCommonLispLeaf(u *unit, i int) bool {
	if u.nodes[i].Kind == "defun_keyword" {
		return u.nodes[i].Parent > 0 && u.nodes[u.nodes[i].Parent].Kind == "defun_header"
	}
	var top int
	for p := u.nodes[i].Parent; p > 0; p = u.nodes[p].Parent {
		if u.nodes[p].Kind == "list_lit" && u.nodes[p].Parent == 0 {
			top = p
			break
		}
	}
	if top == 0 || u.first[top] == 0 {
		return false
	}
	head := strings.ToLower(u.raw(u.first[top]))
	if head == "in-package" {
		arg := u.next[u.first[top]]
		return arg != 0 && u.next[arg] == 0 && has("kwd_lit sym_lit", u.nodes[arg].Kind)
	}
	if head != "defpackage" {
		return false
	}
	pkgName := u.next[u.first[top]]
	if pkgName == 0 || !has("kwd_lit sym_lit", u.nodes[pkgName].Kind) {
		return false
	}
	for opt := u.next[pkgName]; opt != 0; opt = u.next[opt] {
		if u.nodes[opt].Kind != "list_lit" || u.first[opt] == 0 {
			return false
		}
		optHead, _ := lispDesignator(u, u.first[opt])
		if !has("export import-from", optHead) {
			return false
		}
		operands := 0
		for arg := u.next[u.first[opt]]; arg != 0; arg = u.next[arg] {
			if !has("kwd_lit sym_lit", u.nodes[arg].Kind) {
				return false
			}
			operands++
		}
		if (optHead == "export" && operands < 1) || (optHead == "import-from" && operands < 2) {
			return false
		}
	}
	return true
}

func lispTopForm(u *unit, i int, listKind string, heads string) bool {
	top := 0
	for p := i; p > 0; p = u.nodes[p].Parent {
		if u.nodes[p].Kind == listKind {
			top = p
		}
	}
	return top > 0 && u.first[top] != 0 && has(heads, strings.ToLower(u.raw(u.first[top])))
}

func enclosing(u *unit, i int, kind string) int {
	if i > 0 && u.nodes[i].Kind == kind {
		return i
	}
	return u.ancestor(i, kind)
}

// unboundImportLeaf reports whether node i lies inside a recognized import
// construct that does not qualify for direct-scope completeness. Keeping
// directProof false preserves honest partial_provider limits on calls and
// prevents unsafe rename while avoiding a spurious file-wide imports gap.
func unboundImportLeaf(u *unit, i int) bool {
	switch u.file.Lang {
	case "bash":
		if cmd := enclosing(u, i, "command"); cmd > 0 {
			return has("source .", u.raw(u.field(cmd, "name")))
		}
	case "c_sharp":
		return u.ancestor(i, "using_directive") > 0
	case "cpp":
		return u.ancestor(i, "using_declaration") > 0 || u.ancestor(i, "namespace_alias_definition") > 0
	case "circom":
		return u.ancestor(i, "include_directive") > 0
	case "clojure":
		return lispTopForm(u, i, "list_lit", "ns")
	case "commonlisp":
		return lispTopForm(u, i, "list_lit", "defpackage in-package")
	case "dart":
		return u.ancestor(i, "import_or_export") > 0
	case "elixir":
		if call := enclosing(u, i, "call"); call > 0 {
			return has("import alias", u.raw(u.field(call, "target")))
		}
	case "groovy":
		return u.ancestor(i, "groovy_import") > 0
	case "hack", "php":
		return u.ancestor(i, "namespace_use_declaration") > 0
	case "java", "scala", "swift":
		return u.ancestor(i, "import_declaration") > 0
	case "julia":
		if u.ancestor(i, "using_statement") > 0 || u.ancestor(i, "import_statement") > 0 {
			return true
		}
		if call := enclosing(u, i, "call_expression"); call > 0 {
			return u.raw(u.first[call]) == "include"
		}
	case "kotlin":
		return u.ancestor(i, "import_header") > 0
	case "move":
		return u.ancestor(i, "use_declaration") > 0
	case "ocaml":
		return u.ancestor(i, "open_module") > 0
	case "perl":
		return u.ancestor(i, "use_statement") > 0
	case "powershell":
		if cmd := enclosing(u, i, "command"); cmd > 0 {
			return u.first[cmd] != 0 && u.raw(u.first[cmd]) == "."
		}
	case "ql":
		return u.ancestor(i, "importDirective") > 0 || u.ancestor(i, "import") > 0
	case "r":
		if call := enclosing(u, i, "call"); call > 0 {
			return u.raw(u.field(call, "function")) == "source"
		}
	case "ruby":
		if call := enclosing(u, i, "call"); call > 0 {
			return has("require require_relative include", u.raw(u.field(call, "method")))
		}
	case "scheme":
		return lispTopForm(u, i, "list", "import")
	case "solidity":
		return u.ancestor(i, "import_directive") > 0
	case "vue":
		return u.ancestor(i, "import_statement") > 0
	}
	return false
}
