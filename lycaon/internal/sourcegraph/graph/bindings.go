package graph

import (
	"slices"
	"strings"
)

// span is a half-open byte range [start, end) in a document.
type span struct{ start, end int }

func (s span) covers(pos int) bool { return pos >= s.start && pos < s.end }

func (s span) strictlyInside(other span) bool {
	return s.start >= other.start && s.end <= other.end && s != other
}

// bindingReach says where a bound name starts and ends relative to its node.
type bindingReach uint8

const (
	// reachScope means the name is in scope across the whole enclosing scope.
	reachScope bindingReach = iota
	// reachBlock means the name is in scope across its enclosing block.
	reachBlock
	// reachAfterBlock means the name starts after its own node and ends at the
	// end of its enclosing block.
	reachAfterBlock
	// reachAfterScope means the name starts after its own node and ends at the
	// end of its enclosing scope.
	reachAfterScope
	// reachInside means the name is visible only inside its own node.
	reachInside
)

// bindForm describes one syntax node kind that can bind a name to a value.
type bindForm struct {
	kind   string
	target string // child field(s) or node kind(s); empty means the node itself
	reach  bindingReach
	// assign marks a general assignment form whose LHS may be a member or
	// subscript write (which does not bind a bare local name).
	assign bool
}

// bindingRule describes how a language binds names to values and how far
// declarations and value bindings reach.
type bindingRule struct {
	forms    []bindForm
	blocks   string
	blockFns bool
	selfOnly string
	hoistVar string
}

// boundName is one local or member value binding recorded in a scope.
type boundName struct {
	node  int
	reach span
}

// opaqueBinding is a binding form whose bound names could not be read. Any call
// inside its reach in that scope stays open.
type opaqueBinding struct {
	node  int
	reach span
}

// nameBindings holds the value bindings and unreadable binding forms of a
// document.
type nameBindings struct {
	bound  map[symbol][]boundName
	opaque map[int][]opaqueBinding
}

func (nb *nameBindings) hasAny(scope int, name string) bool {
	return len(nb.bound[symbol{scope, name}]) > 0 || len(nb.opaque[scope]) > 0
}

func (nb *nameBindings) hasAfter(scope int, name string, pos int, u *unit) bool {
	for _, b := range nb.bound[symbol{scope, name}] {
		if u.nodes[b.node].Start >= pos {
			return true
		}
	}
	for _, o := range nb.opaque[scope] {
		if u.nodes[o.node].Start >= pos {
			return true
		}
	}
	return false
}

// binders owns name-binding extraction, declaration reach, and shadowing proofs
// for a document.
type binders struct{ doc *document }

// declarationKey returns the scope key under which a bare name finds
// declaration i.
func (b binders) declarationKey(i int, name string) symbol {
	d := b.doc
	if _, apart := d.unit.writtenReceiver(i); apart {
		return symbol{unreachable, name}
	}
	if has(bindingRules[d.unit.file.Lang].selfOnly, d.unit.nodes[i].Kind) {
		return symbol{i, name}
	}
	return symbol{d.scope[i], name}
}

// declarationReach returns the byte span over which declaration i is visible in
// its scope.
func (b binders) declarationReach(i int) span {
	d := b.doc
	u := d.unit
	scope := d.scope[i]
	if i == 0 || len(u.nodes) == 0 {
		return span{0, len(u.text)}
	}
	n := u.nodes[i]
	lang := u.file.Lang
	rule := bindingRules[lang]
	if has(rule.selfOnly, n.Kind) {
		return span{n.Start, n.End}
	}
	if lang == "ocaml" {
		return b.ocamlDeclReach(i, scope)
	}
	if lang == "lua" && n.Kind == "function_declaration" && strings.HasPrefix(strings.TrimSpace(u.raw(i)), "local") {
		blk := b.enclosingBlock(i, scope, rule.blocks)
		return span{n.Start, u.nodes[blk].End}
	}
	if rule.blockFns && d.provider.function(n.Kind) {
		blk := b.enclosingBlock(i, scope, rule.blocks)
		return span{u.nodes[blk].Start, u.nodes[blk].End}
	}
	return span{u.nodes[scope].Start, u.nodes[scope].End}
}

func (b binders) ocamlDeclReach(i, scope int) span {
	u := b.doc.unit
	vd := i
	if u.nodes[i].Kind == "let_binding" && u.nodes[i].Parent > 0 && u.nodes[u.nodes[i].Parent].Kind == "value_definition" {
		vd = u.nodes[i].Parent
	}
	if u.nodes[vd].Kind != "value_definition" {
		return span{u.nodes[scope].Start, u.nodes[scope].End}
	}
	end := u.nodes[scope].End
	if le := u.nodes[vd].Parent; le > 0 && u.nodes[le].Kind == "let_expression" {
		end = u.nodes[le].End
	}
	if ocamlHasRec(u, vd) {
		return span{u.nodes[vd].Start, end}
	}
	return span{u.nodes[vd].End, end}
}

func ocamlHasRec(u *unit, vd int) bool {
	first := u.first[vd]
	if first <= 0 {
		return false
	}
	lead := u.text[u.nodes[vd].Start:u.nodes[first].Start]
	for w := range strings.FieldsSeq(lead) {
		if w == "rec" {
			return true
		}
	}
	return false
}

func (b binders) scopeEnd(scope int) int {
	u := b.doc.unit
	end := u.nodes[scope].End
	if u.file.Lang == "dart" && u.nodes[scope].Kind == "function_signature" {
		sig := scope
		if p := u.nodes[sig].Parent; p > 0 && u.nodes[p].Kind == "method_signature" {
			sig = p
		}
		if next := u.next[sig]; next > 0 && u.nodes[next].Kind == "function_body" {
			return u.nodes[next].End
		}
	}
	return end
}

func (b binders) enclosingBlock(i, scope int, blocks string) int {
	if blocks == "" {
		return scope
	}
	u := b.doc.unit
	for p := u.nodes[i].Parent; p > scope; p = u.nodes[p].Parent {
		if has(blocks, u.nodes[p].Kind) {
			return p
		}
	}
	return scope
}

func (b binders) computeReach(i, scope int, kind bindingReach) span {
	u := b.doc.unit
	n := u.nodes[i]
	rule := bindingRules[u.file.Lang]
	// var declarations in JS/TS hoist to the enclosing function or module scope.
	if rule.hoistVar != "" && kind == reachBlock {
		if p := n.Parent; p > 0 && has(rule.hoistVar, u.nodes[p].Kind) {
			kind = reachScope
		}
	}
	// Fields/properties directly in an open holder span the whole holder.
	if scope > 0 && b.doc.definitions[scope].container() && (kind == reachBlock || kind == reachAfterBlock) {
		kind = reachScope
	}
	switch kind {
	case reachInside:
		return span{n.Start, n.End}
	case reachBlock:
		blk := b.enclosingBlock(i, scope, rule.blocks)
		return span{u.nodes[blk].Start, b.scopeEnd(blk)}
	case reachAfterBlock:
		blk := b.enclosingBlock(i, scope, rule.blocks)
		return span{b.afterEnd(i), b.scopeEnd(blk)}
	case reachAfterScope:
		return span{b.afterEnd(i), b.scopeEnd(scope)}
	default:
		return span{u.nodes[scope].Start, b.scopeEnd(scope)}
	}
}

func (b binders) afterEnd(i int) int {
	u := b.doc.unit
	n := u.nodes[i]
	if u.file.Lang == "ocaml" && n.Kind == "let_binding" && n.Parent > 0 && u.nodes[n.Parent].Kind == "value_definition" {
		return u.nodes[n.Parent].End
	}
	if u.file.Lang == "lua" && n.Kind == "assignment_statement" && n.Parent > 0 && u.nodes[n.Parent].Kind == "variable_declaration" {
		return u.nodes[n.Parent].End
	}
	return n.End
}

// recordParam records all names bound by parameter node p of function fn.
func (b binders) recordParam(fn, p int) {
	u := b.doc.unit
	reach := span{u.nodes[fn].Start, b.scopeEnd(fn)}
	if u.nodes[p].Damage != 0 {
		b.markOpen(fn, p, reach)
		return
	}
	if !b.extract(fn, p, reach, false) {
		b.markOpen(fn, p, reach)
	}
}

// maskNode records a single named binding at node i across its enclosing scope.
func (b binders) maskNode(i int, name string) {
	if name == "" || name == "_" {
		return
	}
	scope := b.doc.scope[i]
	u := b.doc.unit
	b.add(scope, name, i, span{u.nodes[scope].Start, u.nodes[scope].End})
}

func (b binders) add(scope int, name string, node int, reach span) {
	if name == "" || name == "_" {
		return
	}
	nb := &b.doc.bindings
	if nb.bound == nil {
		nb.bound = map[symbol][]boundName{}
	}
	key := symbol{scope, name}
	nb.bound[key] = append(nb.bound[key], boundName{node: node, reach: reach})
}

func (b binders) markOpen(scope, node int, reach span) {
	nb := &b.doc.bindings
	if nb.opaque == nil {
		nb.opaque = map[int][]opaqueBinding{}
	}
	nb.opaque[scope] = append(nb.opaque[scope], opaqueBinding{node: node, reach: reach})
}

// record inspects node i and records any value bindings it introduces.
func (b binders) record(i int) {
	d := b.doc
	u := d.unit
	lang := u.file.Lang
	n := u.nodes[i]
	if lang == "clojure" || lang == "commonlisp" || lang == "scheme" {
		b.recordLisp(i)
		return
	}
	rule, ok := bindingRules[lang]
	if !ok || len(rule.forms) == 0 {
		return
	}
	for _, form := range rule.forms {
		if form.kind != n.Kind {
			continue
		}
		if b.skipForm(lang, i, form) {
			return
		}
		scope := d.scope[i]
		reach := b.computeReach(i, scope, form.reach)
		if n.Damage != 0 {
			b.markOpen(scope, i, reach)
			return
		}
		if form.target == "" {
			target := i
			if lang == "swift" && n.Kind == "value_binding_pattern" && u.first[i] == 0 && n.Parent > 0 {
				target = n.Parent
			}
			if !b.extract(scope, target, reach, form.assign) {
				b.markOpen(scope, target, reach)
			}
			return
		}
		matched := false
		for c := u.first[i]; c != 0; c = u.next[c] {
			cn := u.nodes[c]
			if !has(form.target, cn.Field) && !has(form.target, cn.Kind) {
				continue
			}
			matched = true
			if !b.extract(scope, c, reach, form.assign) {
				b.markOpen(scope, c, reach)
			}
		}
		if !matched && !form.assign {
			// Known forms where a target child is optional (e.g. bare catch {}).
			if !has("catch_clause catch_block except_clause declaration property_declaration variable_declaration", n.Kind) {
				b.markOpen(scope, i, reach)
			}
		}
		return
	}
}

func (b binders) skipForm(lang string, i int, form bindForm) bool {
	u := b.doc.unit
	n := u.nodes[i]
	switch lang {
	case "jsonnet":
		// A bind with a function field is a function declaration, not a value.
		return n.Kind == "bind" && u.field(i, "function") >= 0
	case "ocaml":
		// A let_binding that defines a function (has parameters) is handled as a declaration.
		if n.Kind == "let_binding" {
			pat := u.field(i, "pattern")
			if pat > 0 && u.next[pat] > 0 && u.nodes[u.next[pat]].Kind == "parameter" {
				return true
			}
		}
	case "r":
		if n.Kind == "binary_operator" {
			if !has("<- = <<-", u.operator(i)) {
				return true
			}
			if _, def := b.doc.definitions[i]; def {
				return true
			}
		}
	case "julia":
		if n.Kind == "assignment" {
			if _, def := b.doc.definitions[i]; def {
				return true
			}
		}
	case "c", "cpp":
		// A declaration with init_declarator is handled by init_declarator.
		// A plain function prototype (function_declarator with an identifier) is not a variable.
		if n.Kind == "declaration" {
			for c := u.first[i]; c != 0; c = u.next[c] {
				if u.nodes[c].Kind == "init_declarator" {
					return true
				}
				if u.nodes[c].Kind == "function_declarator" {
					if decl := u.field(c, "declarator"); decl > 0 && u.nodes[decl].Kind == "identifier" {
						return true
					}
				}
			}
		}
	case "lua":
		// variable_declaration with an assignment_statement inside is handled by assignment_statement.
		if n.Kind == "variable_declaration" && u.first[i] > 0 && u.nodes[u.first[i]].Kind == "assignment_statement" {
			return true
		}
	case "elixir":
		// Only record stab_clause inside fn/case/receive, not module bodies.
		return false
	}
	return false
}

func (b binders) recordLisp(i int) {
	u := b.doc.unit
	n := u.nodes[i]
	if !has("list list_lit", n.Kind) || forms(u).quoted(i) {
		return
	}
	head := forms(u).head(i)
	if !has("let let* letrec letrec* binding loop when-let if-let destructuring-bind multiple-value-bind", head) {
		return
	}
	bindingsNode := u.next[u.first[i]]
	if bindingsNode == 0 {
		return
	}
	scope := b.doc.scope[i]
	reach := span{n.Start, n.End}
	if u.file.Lang == "clojure" && u.nodes[bindingsNode].Kind == "vec_lit" {
		elems := u.children(bindingsNode)
		for k := 0; k < len(elems); k += 2 {
			if !b.extract(scope, elems[k], reach, false) {
				b.markOpen(scope, elems[k], reach)
			}
		}
		return
	}
	for c := u.first[bindingsNode]; c != 0; c = u.next[c] {
		if _, def := b.doc.definitions[c]; def {
			continue
		}
		target := c
		if has("list list_lit", u.nodes[c].Kind) && u.first[c] != 0 {
			target = u.first[c]
		}
		if !b.extract(scope, target, reach, false) {
			b.markOpen(scope, target, reach)
		}
	}
}

// extract walks a binding target node t and records every identifier it binds.
// It returns false when t contains a form that cannot be read cleanly.
func (b binders) extract(scope, t int, reach span, assign bool) bool {
	u := b.doc.unit
	n := u.nodes[t]
	if n.Damage != 0 {
		return false
	}
	if isBindingLeaf(n.Kind) {
		b.add(scope, u.name(t), t, reach)
		return true
	}
	if isIgnoredBinding(n.Kind) {
		return true
	}
	if assign && isNonBindingTarget(n.Kind) {
		return true
	}
	if field, ok := singleBindingChild[n.Kind]; ok {
		if child := u.field(t, strings.Fields(field)...); child >= 0 {
			return b.extract(scope, child, reach, assign)
		}
		if !has(bindingContainers, n.Kind) {
			return b.extractFirstChild(scope, t, reach, assign)
		}
	}
	if has(bindingContainers, n.Kind) {
		for c := u.first[t]; c != 0; c = u.next[c] {
			cn := u.nodes[c]
			if has(skipBindingFields, cn.Field) || has(skipBindingKinds, cn.Kind) {
				continue
			}
			// In Julia, Groovy, Circom, or Dart assignment / for_binding / pattern_assignment, only the LHS binds names.
			if has("julia groovy circom dart", u.file.Lang) && has("assignment assignment_expression compound_assignment_expression for_binding pattern_assignment pattern_variable_declaration", n.Kind) && c != u.first[t] {
				break
			}
			if !b.extract(scope, c, reach, assign) {
				return false
			}
		}
		return true
	}
	return false
}

func (b binders) extractFirstChild(scope, t int, reach span, assign bool) bool {
	u := b.doc.unit
	for c := u.first[t]; c != 0; c = u.next[c] {
		cn := u.nodes[c]
		if has(skipBindingFields, cn.Field) || has(skipBindingKinds, cn.Kind) {
			continue
		}
		return b.extract(scope, c, reach, assign)
	}
	return true
}

// shadowed reports whether name at site is hidden by a local or member value
// binding or by an unreadable binding form in frame f.
func (b binders) shadowed(f frame, name string, site int) bool {
	d := b.doc
	u := d.unit
	sitePos := u.nodes[site].Start
	partEnd := -1
	if f.part != 0 {
		partEnd = u.nodes[f.part].End
	}
	for _, o := range d.bindings.opaque[f.owner] {
		if partEnd >= 0 && u.nodes[o.node].Start >= partEnd {
			continue
		}
		if o.reach.covers(sitePos) {
			return true
		}
	}
	list := d.bindings.bound[symbol{f.owner, name}]
	if len(list) == 0 {
		return false
	}
	for _, bn := range list {
		if partEnd >= 0 && u.nodes[bn.node].Start >= partEnd {
			continue
		}
		if partEnd >= 0 {
			if bn.node < site {
				return true
			}
			continue
		}
		if bn.reach.covers(sitePos) {
			return true
		}
	}
	return false
}

// writeNodes lists the binding nodes of name in frame f in source order, up to
// f.part's end when f stands in front of a body.
func (b binders) writeNodes(f frame, name string) []int {
	list := b.doc.bindings.bound[symbol{f.owner, name}]
	if len(list) == 0 {
		return nil
	}
	u := b.doc.unit
	partEnd := -1
	if f.part != 0 {
		partEnd = u.nodes[f.part].End
	}
	out := make([]int, 0, len(list))
	for _, bn := range list {
		if partEnd >= 0 && u.nodes[bn.node].Start >= partEnd {
			continue
		}
		out = append(out, bn.node)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// narrowDeclsByReach removes declarations whose reach strictly contains another
// matching declaration's reach in the same scope (inner block or later OCaml
// let shadows outer).
func narrowDeclsByReach(list []binding) []binding {
	if len(list) <= 1 {
		return list
	}
	var out []binding
	for i, a := range list {
		shadowed := false
		for j, other := range list {
			if i != j && other.reach.strictlyInside(a.reach) {
				shadowed = true
				break
			}
		}
		if !shadowed {
			out = append(out, a)
		}
	}
	if len(out) == len(list) {
		return list
	}
	return slices.Clip(out)
}
