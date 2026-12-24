package graph

import "strings"

// Member invocation syntax by grammar. A member node's first child is its
// receiver. Variables are run-time values by construction. Invocations are
// call kinds that carry their receiver and member directly. Grammars absent
// here have no receiver syntax, or name the receiver in an object, receiver
// or invocant field of the call itself.
type memberForm struct{ members, variables, invocations string }

var memberSyntax = map[string]memberForm{
	"apex":       {},
	"c":          {members: "field_expression"},
	"c_sharp":    {members: "member_access_expression"},
	"cairo":      {members: "field_expression"},
	"clojure":    {},
	"cpp":        {members: "field_expression"},
	"dart":       {},
	"elixir":     {members: "dot"},
	"go":         {members: "selector_expression"},
	"groovy":     {members: "dotted_identifier"},
	"hack":       {members: "selection_expression", variables: "variable"},
	"java":       {},
	"javascript": {members: "member_expression"},
	"jsonnet":    {members: "fieldaccess"},
	"julia":      {members: "field_expression"},
	"kotlin":     {members: "navigation_expression"},
	"lua":        {members: "method_index_expression dot_index_expression"},
	"move":       {invocations: "dot_expression"},
	"ocaml":      {members: "method_invocation"},
	"perl":       {variables: "scalar", invocations: "method_call_expression"},
	"php":        {variables: "variable_name"},
	"powershell": {variables: "variable", invocations: "invokation_expression"},
	"python":     {members: "attribute"},
	"ql":         {invocations: "qualified_expr"},
	"r":          {members: "extract_operator"},
	"ruby":       {},
	"rust":       {members: "field_expression"},
	"scala":      {members: "field_expression"},
	"solidity":   {members: "member_expression"},
	"swift":      {members: "navigation_expression"},
	"typescript": {members: "member_expression"},
	"vue":        {members: "member_expression"},
}

// Keyword receivers denote the current instance.
const instanceKinds = "this self super this_expression self_expression super_expression"

// Element access yields a value, never a static container.
const elementKinds = "subscript subscript_expression index_expression element_access_expression array_access element_reference"

// receiver returns the receiver and member of a member invocation, or -1.
func (u *unit) receiver(i int) (int, int) {
	form, ok := memberSyntax[u.file.Lang]
	if !ok {
		return -1, -1
	}
	switch u.file.Lang {
	case "dart":
		// The member is the selector before the argument selector.
		p := u.previous(i)
		if p < 0 || u.nodes[p].Kind != "selector" || u.first[p] == 0 || !has("unconditional_assignable_selector conditional_assignable_selector", u.nodes[u.first[p]].Kind) {
			return -1, -1
		}
		return u.previous(p), u.firstName(u.first[p])
	case "clojure":
		// (.method receiver) is Java member invocation reader syntax.
		head := u.first[i]
		if head == 0 || u.next[head] == 0 || len(u.raw(head)) < 2 || u.raw(head)[0] != '.' {
			return -1, -1
		}
		return u.next[head], head
	}
	if has(form.invocations, u.nodes[i].Kind) {
		r := u.field(i, "object", "invocant")
		if r < 0 {
			r = u.first[i]
		}
		return r, u.memberName(i, r)
	}
	if u.invokesReceiver(i) {
		return -1, -1
	}
	if r := u.field(i, "object", "receiver", "invocant"); r >= 0 {
		return r, u.field(i, "name", "method")
	}
	j := u.field(i, "function", "name", "callee", "method", "target")
	if j < 0 && u.first[i] > 0 {
		j = u.first[i]
	}
	for j >= 0 && u.nodes[j].Kind == "expression" && u.first[j] > 0 && u.next[u.first[j]] == 0 {
		j = u.first[j]
	}
	// A member node with nothing after its receiver invokes the receiver.
	if j < 0 || !has(form.members, u.nodes[j].Kind) || u.first[j] == 0 || u.next[u.first[j]] == 0 {
		return -1, -1
	}
	r := u.first[j]
	return r, u.memberName(j, r)
}

// memberName is the last name-like child after the receiver r, or among
// all children when r is -1.
func (u *unit) memberName(i, r int) int {
	m := -1
	c := u.first[i]
	if r >= 0 {
		c = u.next[r]
	}
	for ; c != 0; c = u.next[c] {
		k := u.nodes[c].Kind
		switch {
		case isName(k) || has("member_name method method_name predicateName", k):
			m = c
		case has("navigation_suffix unconditional_assignable_selector qualified_identifier qualifiedRhs", k):
			if n := u.memberName(c, -1); n >= 0 {
				m = n
			}
		}
	}
	return m
}

func (u *unit) previous(i int) int {
	p := u.nodes[i].Parent
	if p < 0 {
		return -1
	}
	prev := -1
	for c := u.first[p]; c != 0 && c != i; c = u.next[c] {
		prev = c
	}
	return prev
}

// receiverName follows single-child wrappers to a name or leaf, or -1.
func (u *unit) receiverName(r int) int {
	for r >= 0 && !isName(u.nodes[r].Kind) {
		c := u.first[r]
		if c == 0 {
			return r
		}
		if u.next[c] != 0 {
			return -1
		}
		r = c
	}
	return r
}

// dynamicReceiver reports a receiver whose value is fixed only at run time:
// a variable, the current instance, a call result or a name bound to a
// local value. A receiver naming an import, module or class is static.
func (d *document) dynamicReceiver(i, r int) bool {
	k := d.unit.nodes[r].Kind
	if has(memberSyntax[d.unit.file.Lang].variables, k) || has(instanceKinds+" "+elementKinds, k) || d.provider.call(k) {
		return true
	}
	if has(memberSyntax[d.unit.file.Lang].members, k) {
		if inner, _ := d.unit.receiverOf(r); inner >= 0 {
			return d.dynamicReceiver(i, inner)
		}
		return false
	}
	n := d.unit.receiverName(r)
	if n < 0 {
		return false
	}
	name := d.unit.name(n)
	for owner := d.owner[i]; ; owner = d.owner[owner] {
		// As in lookup, an enclosing Python class is not a closure.
		if d.unit.file.Lang == "python" && owner != d.owner[i] && d.definitions[owner].kind == "class" {
			continue
		}
		k := symbol{owner, name}
		if d.pyWrites[k] || d.shadowed(k, i) {
			return true
		}
		if _, ok := d.imports[k]; ok {
			return false
		}
		if local := d.symbols[k]; len(local) > 0 {
			for _, b := range local {
				if b.kind != "class" && b.kind != "module" {
					return true
				}
			}
			return false
		}
		if owner == 0 {
			return false
		}
	}
}

// invokesReceiver reports a call of its receiver's value, such as Ruby's
// f().(): a receiver followed directly by the arguments, naming no member.
func (u *unit) invokesReceiver(i int) bool {
	r := u.field(i, "object", "receiver", "invocant")
	return r >= 0 && u.field(i, "name", "method") < 0 && u.next[r] > 0 && u.nodes[u.next[r]].Field == "arguments"
}

// receiverOf returns the receiver of a member node.
func (u *unit) receiverOf(j int) (int, int) {
	if u.first[j] == 0 {
		return -1, -1
	}
	return u.first[j], u.memberName(j, u.first[j])
}

// Expressions that produce a callee value at run time: a parenthesized or
// dereferenced expression, an operator, a number, an element, an expansion or
// an optional chain.
const computedKinds = "parenthesized_expression pointer_expression bracket_index_expression indexing_expression subset subset2 optional_chain array_literal dictionary_literal simple_expansion expansion command_substitution tuple_expression comparison_expression additive_expression multiplicative_expression equality_expression conjunction_expression disjunction_expression infix_expression nil_coalescing_expression range_expression ternary_expression"

// Literals have a word in them that is not the name of a callee.
const literalKinds = "struct_expression key_path_expression"

// computed reports a callee whose value its own syntax produces at run time:
// a call result, a variable, a function literal, an expression of
// computedKinds or elementKinds, or a member access with nothing after its
// receiver.
func (u *unit) computed(j int) bool {
	if j < 0 {
		return false
	}
	form, provider := memberSyntax[u.file.Lang], providers[u.file.Lang]
	value := j
	for u.first[value] != 0 && u.next[u.first[value]] == 0 {
		value = u.first[value]
	}
	if kind := u.nodes[value].Kind; strings.HasPrefix(kind, "number") || strings.HasPrefix(kind, "numeric") || strings.HasPrefix(kind, "integer") || has(literalKinds, kind) {
		return true
	}
	// Nodes are in preorder, so the callee's subtree follows it contiguously.
	for k := j; k == j || k < len(u.nodes) && u.nodes[k].Parent >= j; k++ {
		kind := u.nodes[k].Kind
		if has(computedKinds+" "+elementKinds+" "+form.variables, kind) || provider.call(kind) || provider.function(kind) {
			return true
		}
		if has(form.members, kind) && (u.first[k] == 0 || u.next[u.first[k]] == 0) {
			return true
		}
	}
	return false
}
