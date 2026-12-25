package graph

import (
	"iter"
	"slices"
	"strings"
)

// scoping is what a language lets a name mean by where it stands. Each entry
// lists node kinds, or Parent.field for one field of a kind. A declaration's
// parts in front of its body are listed where a call can stand in them.
type scoping struct {
	// outside parts run where the declaration stands, before it exists.
	outside string
	// beside parts see the parameters and nothing that the body declares.
	beside string
	// unsettled parts see the parameters. Which of a name in the body and one
	// around the declaration they mean depends on more than the text.
	unsettled string
	// classBody means that statements directly in a closed holder reach what it
	// holds.
	classBody bool
	// stars means that an import of * may bring any name into its scope.
	stars bool
}

var webScoping = scoping{outside: "class_heritage decorator", beside: "formal_parameters"}

// scopings has an entry for every language with functions. An empty one says
// that no part in front of a body can call a name that the body declares.
var scopings = map[string]scoping{
	"apex":       {},
	"bash":       {},
	"c":          {},
	"c_sharp":    {unsettled: "parameter_list constructor_initializer"},
	"cairo":      {},
	"circom":     {},
	"clojure":    {},
	"commonlisp": {unsettled: "defun_header"},
	"cpp":        {},
	"dart":       {unsettled: "formal_parameter_list initializers"},
	"elixir":     {},
	"go":         {},
	"groovy":     {unsettled: "parameter_list"},
	"hack":       {unsettled: "parameters"},
	"java":       {},
	"javascript": webScoping,
	"jsonnet":    {beside: "params"},
	"julia":      {beside: "signature"},
	"kotlin":     {beside: "function_value_parameters", unsettled: "primary_constructor delegation_specifier"},
	"lua":        {},
	"move":       {},
	"ocaml":      {beside: "parameter"},
	"perl":       {unsettled: "signature"},
	"php":        {unsettled: "formal_parameters"},
	"powershell": {beside: "function_parameter_declaration param_block"},
	"promql":     {},
	"python": {
		outside:   "default_parameter.value typed_default_parameter.value typed_default_parameter.type typed_parameter.type function_definition.return_type class_definition.superclasses",
		classBody: true, stars: true,
	},
	"ql":         {},
	"r":          {unsettled: "parameters"},
	"ruby":       {outside: "class.superclass", unsettled: "method_parameters lambda_parameters"},
	"rust":       {},
	"scala":      {beside: "parameters", unsettled: "class_parameters extends_clause"},
	"scheme":     {},
	"solidity":   {unsettled: "inheritance_specifier modifier_invocation"},
	"swift":      {beside: "function_declaration.default_value"},
	"typescript": webScoping,
	"vue":        webScoping,
}

// stands reports whether node i is one of the listed parts.
func (u *unit) stands(i int, parts string) bool {
	if parts == "" || i <= 0 {
		return false
	}
	n := u.nodes[i]
	return has(parts, n.Kind) || n.Field != "" && strings.Contains(parts, ".") && has(parts, u.nodes[n.Parent].Kind+"."+n.Field)
}

// heads reports whether node i stands in front of the body of its declaration.
// The parts of a function that could not be read belong to no declaration.
func (u *unit) heads(i, scope int) bool {
	if scope == 0 {
		return false
	}
	for ; i != scope; i = u.nodes[i].Parent {
		if n := u.nodes[i]; n.Field == "body" || has("function_body class_body block script_block_body", n.Kind) {
			return false
		}
	}
	return true
}

// place sets the scope that node i stands in, the part of it in front of its body,
// and the declaration that i belongs to.
func (d *document) place(i int) {
	u, rules := d.unit, scopings[d.unit.file.Lang]
	parent := u.nodes[i].Parent
	scope, part := d.scope[parent], d.part[parent]
	if d.opens(parent) {
		scope, part = parent, 0
	} else if enclosing := d.following[parent]; enclosing != 0 && !d.statement(i) {
		scope, part = enclosing, 0
	}
	switch {
	case u.stands(i, rules.outside) && u.heads(i, scope):
		scope, part = d.scope[scope], d.part[scope]
	case part == 0 && (u.stands(i, rules.beside) || u.stands(i, rules.unsettled) || u.shortHead(scope) == i) && u.heads(i, scope):
		part = i
	}
	d.within(i, scope, part)
}

func (d *document) within(i, scope, part int) {
	d.scope[i], d.part[i] = scope, part
	for ; scope != 0; scope = d.scope[scope] {
		if _, unnamed := d.unnamed[scope]; !unnamed {
			break
		}
	}
	d.owner[i] = scope
}

// frame is one scope around a use, seen from where the use stands in it.
type frame struct {
	doc   *document
	owner int
	part  int
	// at is the use, or the scope inside this one that has it.
	at int
	// sealed means that the use does not see the functions of this scope.
	sealed bool
	// inherits means that a holder between the use and this scope has members
	// from elsewhere, which hide the names of this one.
	inherits bool
}

// frames yields the scopes whose names a bare name at node i can mean, from the
// inside out.
func (d *document) frames(i int) iter.Seq[frame] {
	rules, holders := scopings[d.unit.file.Lang], holdings[d.unit.file.Lang]
	return func(yield func(frame) bool) {
		f := frame{doc: d}
		for f.at = i; ; f.at = f.owner {
			f.owner, f.part = d.scope[f.at], d.part[f.at]
			kind := d.unit.nodes[f.owner].Kind
			reached := !has(holders.closed, kind) || rules.classBody && f.at == i
			if reached && !yield(f) || f.owner == 0 {
				return
			}
			f.sealed = f.sealed || has(holders.sealed, kind) && !d.globs[f.owner] && !has("function macro", d.definitions[f.owner].kind)
			f.inherits = f.inherits || d.inherits(f.owner)
		}
	}
}

// declared lists the declarations of a name that the use can mean here.
func (f frame) declared(name string) []binding {
	if f.part != 0 {
		return nil
	}
	list := f.doc.symbols[symbol{f.owner, name}]
	if !slices.ContainsFunc(list, func(b binding) bool { return !f.reaches(b) }) {
		return list
	}
	var seen []binding
	for _, b := range list {
		if f.reaches(b) {
			seen = append(seen, b)
		}
	}
	return seen
}

// imported is the import of a name that the use can mean here.
func (f frame) imported(name string) (imported, bool) {
	if f.part != 0 || f.sealed {
		return imported{}, false
	}
	imp, ok := f.doc.imports[symbol{f.owner, name}]
	return imp, ok
}

// open reports an import here that may bring any name.
func (f frame) open() bool {
	_, star := f.imported("*")
	return star && scopings[f.doc.unit.file.Lang].stars
}

// writes lists the parameters and variables of a name that the use can mean
// here, in the order of the text.
func (f frame) writes(name string) []int {
	list := f.doc.masks[symbol{f.owner, name}]
	if f.part == 0 {
		return list
	}
	end := f.doc.unit.nodes[f.part].End
	if past := slices.IndexFunc(list, func(w int) bool { return f.doc.unit.nodes[w].Start >= end }); past >= 0 {
		return list[:past]
	}
	return list
}

// unsettled reports a name that the body declares and that a use in front of the
// body may or may not mean.
func (f frame) unsettled(name string) bool {
	if f.part == 0 || !f.doc.unit.stands(f.part, scopings[f.doc.unit.file.Lang].unsettled) {
		return false
	}
	key := symbol{f.owner, name}
	_, brought := f.doc.imports[key]
	return brought || len(f.doc.symbols[key]) > 0 || len(f.doc.masks[key]) > len(f.writes(name))
}
