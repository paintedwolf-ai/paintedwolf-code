package graph

import (
	"slices"
	"strconv"
	"strings"
)

// holding lists the nodes of a grammar that hold declarations of their own. What
// a name means by where it stands and which declarations have a scope both come
// from here.
type holding struct {
	// open holders let a bare name inside them mean what they hold. Closed ones
	// ask for a receiver or a path.
	open, closed string
	// sealed holders do not see the functions around them.
	sealed string
	// absolute means that a holder's name means the same everywhere in a file, so
	// no seal hides it.
	absolute bool
	// unnamed holders have no name of their own. A body is one only where what it
	// belongs to is not already a holder or a function.
	unnamed string
	// bases are the parts of a holder, by node or field, that name where it
	// inherits members from.
	bases string
}

var typescriptHolding = holding{closed: "class_declaration abstract_class_declaration class object", open: "internal_module module", unnamed: "object"}

// holdings leaves out the languages in which functions stand in no holder.
var holdings = map[string]holding{
	"apex":    {open: "class_declaration interface_declaration", bases: "superclass interfaces extends_interfaces"},
	"c_sharp": {open: "class_declaration struct_declaration record_declaration interface_declaration namespace_declaration", bases: "base_list"},
	"cairo":   {open: "mod_item", closed: "impl_item trait_item", sealed: "mod_item"},
	"cpp":     {open: "namespace_definition class_specifier struct_specifier union_specifier", bases: "base_class_clause"},
	"dart":    {open: "class_definition mixin_declaration extension_declaration extension_type_declaration enum_declaration"},
	"elixir":  {open: "call", sealed: "call", absolute: true},
	"groovy":  {open: "class_definition closure", unnamed: "closure", bases: "superclass"},
	"hack":    {open: "namespace_declaration", closed: "class_declaration trait_declaration interface_declaration"},
	"java": {
		open:    "class_declaration interface_declaration enum_declaration record_declaration annotation_type_declaration class_body",
		unnamed: "class_body", bases: "superclass super_interfaces extends_interfaces",
	},
	"javascript": {closed: "class_declaration class object", unnamed: "object"},
	"jsonnet":    {open: "object", unnamed: "object"},
	"julia":      {open: "module_definition struct_definition", sealed: "module_definition"},
	"kotlin": {
		open:    "class_declaration object_declaration enum_entry object_literal",
		unnamed: "object_literal", bases: "delegation_specifier",
	},
	"move":   {open: "module_declaration script_declaration", unnamed: "script_declaration", sealed: "module_declaration script_declaration", absolute: true},
	"ocaml":  {open: "module_definition class_definition"},
	"perl":   {open: "package_statement class_statement", sealed: "package_statement class_statement", absolute: true},
	"php":    {open: "namespace_definition", closed: "class_declaration trait_declaration interface_declaration enum_declaration anonymous_class", unnamed: "anonymous_class"},
	"python": {closed: "class_definition"},
	"ql":     {open: "module dataclass", bases: "typeExpr"},
	"ruby":   {open: "class module singleton_class do_block", unnamed: "singleton_class do_block", bases: "superclass"},
	"rust":   {open: "mod_item", closed: "impl_item trait_item", sealed: "mod_item"},
	"scala": {
		open:    "class_definition object_definition trait_definition enum_definition package_object given_definition extension_definition template_body",
		unnamed: "extension_definition template_body", bases: "extends_clause",
	},
	"solidity":   {open: "contract_declaration interface_declaration library_declaration", bases: "inheritance_specifier"},
	"swift":      {open: "class_declaration protocol_declaration", bases: "inheritance_specifier"},
	"typescript": typescriptHolding,
	"vue":        typescriptHolding,
}

func (h holding) has(kind string) bool { return has(h.open, kind) || has(h.closed, kind) }

func holds(lang, kind string) bool { return holdings[lang].has(kind) }

// holder reports a node whose declarations have a scope of their own.
func (u *unit) holder(i int) bool {
	switch kind := u.nodes[i].Kind; {
	case !holds(u.file.Lang, kind):
		return false
	case kind == "namespace_definition" && u.file.Lang == "cpp":
		// The names of an unnamed namespace belong to the code around it.
		return u.field(i, "name") >= 0
	case u.file.Lang == "elixir":
		return false // Its modules are calls, which only their tag tells apart.
	}
	return true
}

func (u *unit) unnamed(i int) bool { return has(holdings[u.file.Lang].unnamed, u.nodes[i].Kind) }

// declares reports a holder that has a name of its own.
func (u *unit) declares(i int) bool { return u.holder(i) && !u.unnamed(i) }

// container reports a declaration that holds others.
func (b binding) container() bool {
	return b.kind == "class" || b.index != 0 && b.doc.unit.declares(b.index)
}

// holdUnnamed gives a holder that declares no name a scope, unless it is the body
// of something that has one.
func (d *document) holdUnnamed(i int) {
	u := d.unit
	if !u.holder(i) || d.opens(u.nodes[i].Parent) {
		return
	}
	d.unnamed[i] = d.prefix(d.scope[i]) + anonymous(u.nodes[i])
}

func anonymous(n Node) string { return "<anonymous@" + strconv.Itoa(n.Start) + ">" }

// opens reports a node that is a scope for the names inside it.
func (d *document) opens(i int) bool {
	if _, held := d.unnamed[i]; held || i == 0 {
		return held
	}
	b, ok := d.definitions[i]
	return ok && (b.container() || has("function macro", b.kind))
}

// prefix is what the qualified name of a declaration starts with in a scope.
func (d *document) prefix(scope int) string {
	name, held := d.unnamed[scope]
	switch {
	case held:
	case scope == 0:
		name = d.module
	default:
		name = d.definitions[scope].qualified
	}
	if name == "" {
		return ""
	}
	return name + "."
}

// follow scopes what stands after a statement that opens a package without a
// block. A file with one such statement is that package.
func (d *document) follow(i int) {
	u := d.unit
	if d.statement(i) && d.opens(i) {
		for j := u.first[u.nodes[i].Parent]; j != 0; j = u.next[j] {
			if j != i && d.statement(j) {
				d.following[u.nodes[i].Parent] = i
				return
			}
		}
	}
}

func (d *document) statement(i int) bool {
	u := d.unit
	if u.file.Lang != "perl" && u.file.Lang != "php" || !has("package_statement class_statement namespace_definition", u.nodes[i].Kind) {
		return false
	}
	for j := u.first[i]; j != 0; j = u.next[j] {
		if has("block compound_statement", u.nodes[j].Kind) {
			return false
		}
	}
	return true
}

// receiver is what the name of a declaration is written behind, as the M of Lua's
// function M.run. Only that receiver reaches such a name, wherever it stands.
func (u *unit) writtenReceiver(i int) (string, bool) {
	switch lang, kind := u.file.Lang, u.nodes[i].Kind; {
	case lang == "lua" && kind == "function_declaration":
		if name := u.field(i, "name"); name > 0 && has("dot_index_expression method_index_expression", u.nodes[name].Kind) {
			return u.raw(u.first[name]), true
		}
	case lang == "kotlin" && kind == "function_declaration":
		if first := u.first[i]; first > 0 {
			for j := first; j != 0; j = u.next[j] {
				if u.nodes[j].Kind == "receiver_type" {
					return u.raw(j), true
				}
			}
		}
	case lang == "ruby" && kind == "singleton_method":
		if on := u.first[i]; on > 0 && u.raw(on) != "self" {
			return u.raw(on), true
		}
	case lang == "go" && kind == "method_declaration", lang == "ocaml" && kind == "method_definition", lang == "jsonnet" && kind == "field":
		return "", true
	}
	return "", false
}

// unreachable is the scope of names that need a receiver.
const unreachable = -1

// binds is the key under which a bare name finds declaration i.
func (d *document) binds(i int, name string) symbol {
	if _, apart := d.unit.writtenReceiver(i); apart {
		return symbol{unreachable, name}
	}
	return symbol{d.scope[i], name}
}

// inherits reports a scope whose members come partly from elsewhere.
func (d *document) inherits(scope int) bool {
	u := d.unit
	bases := holdings[u.file.Lang].bases
	if bases == "" || scope <= 0 {
		return false
	}
	if _, unnamed := d.unnamed[scope]; unnamed {
		return has("class_body object_literal template_body", u.nodes[scope].Kind)
	}
	b := d.definitions[scope]
	if u.file.Lang == "cpp" && b.kind == "function" {
		return strings.Contains(b.name, "::")
	}
	if !b.container() {
		return false
	}
	for j := u.first[scope]; j != 0; j = u.next[j] {
		if n := u.nodes[j]; has(bases, n.Kind) || has(bases, n.Field) {
			return true
		}
	}
	return false
}

// inherited reports a name that the use may take from a base instead of from this
// frame, since a holder other than this one has a member of that name.
func (f frame) inherited(name string) bool {
	return f.inherits && slices.ContainsFunc(f.doc.members[name], func(holder int) bool { return holder != f.owner })
}

// reaches reports whether the use sees this declaration of the frame. A bare name
// in Ruby calls a method of self, which is the class in its body and in its own
// methods, and an object in the others.
func (f frame) reaches(b binding) bool {
	u := f.doc.unit
	if f.sealed && b.kind != "macro" {
		return b.container() && holdings[u.file.Lang].absolute
	}
	if u.file.Lang != "ruby" || !has("method singleton_method", u.nodes[b.index].Kind) {
		return true
	}
	ofClass := u.nodes[b.index].Kind == "singleton_method"
	within := u.nodes[f.at].Kind
	if f.owner == 0 {
		return !ofClass || !has("method singleton_method class module", within)
	}
	if !has("class module", u.nodes[f.owner].Kind) {
		return !has("class module singleton_class", within)
	}
	switch {
	case within == "method":
		return !ofClass
	case has("class module singleton_class", within):
		return false
	case within == "do_block":
		return true
	default:
		return ofClass
	}
}
