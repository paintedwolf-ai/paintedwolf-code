package graph

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/callform"
)

// roots are the names that every class of a language has without writing a base.
var roots = map[string]string{
	"apex":    "clone equals hashCode toString",
	"c_sharp": "Equals Finalize GetHashCode GetType MemberwiseClone ReferenceEquals ToString",
	"groovy":  "clone equals finalize getClass hashCode notify notifyAll toString wait",
	"java":    "clone equals finalize getClass hashCode notify notifyAll toString wait",
	"kotlin":  "equals hashCode toString",
	"scala":   "asInstanceOf clone eq equals finalize getClass hashCode isInstanceOf ne notify notifyAll synchronized toString wait",
}

// elsewhere stands for a base that the file does not name.
const elsewhere = ""

// inherits reports a name that the use at node i may take from a base of a scope
// between it and owner. Such a member hides what owner declares.
func (d *document) inherits(i, owner int, name string) bool {
	if holdings[d.unit.file.Lang].bases == "" {
		return false
	}
	for at := i; d.scope[at] != owner; at = d.scope[at] {
		if d.brings(d.scope[at], at, name, map[int]bool{}) {
			return true
		}
	}
	return false
}

// brings reports a scope that may have a member of a name from outside its own
// text: from a base, from another part of it, or from a base that this file does
// not show.
func (d *document) brings(scope, at int, name string, seen map[int]bool) bool {
	seen[scope] = true
	if d.classlike(scope) && has(roots[d.unit.file.Lang], name) {
		return true
	}
	parts := slices.DeleteFunc(d.parts(scope), func(part int) bool { return part == scope })
	for _, base := range d.bases(scope, at) {
		holders := d.baseHolders(scope, base)
		if !slices.ContainsFunc(holders, d.complete) {
			return true
		}
		parts = append(parts, holders...)
	}
	return slices.ContainsFunc(parts, func(part int) bool {
		key := symbol{part, name}
		return !seen[part] && (len(d.symbols[key]) > 0 || len(d.masks[key]) > 0 || d.brings(part, 0, name, seen))
	})
}

func (d *document) classlike(scope int) bool {
	if _, unnamed := d.unnamed[scope]; unnamed {
		return has("class_body object_literal template_body", d.unit.nodes[scope].Kind)
	}
	return d.definitions[scope].container() && !has("namespace_definition namespace_declaration", d.unit.nodes[scope].Kind)
}

// parts lists the holders in this file that declare the same thing as a scope.
func (d *document) parts(scope int) []int {
	b, ok := d.definitions[scope]
	if !ok || !b.container() {
		return nil
	}
	return containers(d.symbols[d.binds(scope, b.name)])
}

func containers(list []binding) []int {
	var out []int
	for _, b := range list {
		if b.container() {
			out = append(out, b.index)
		}
	}
	return out
}

// baseHolders finds what a base names in this file.
func (d *document) baseHolders(scope int, base string) []int {
	if base == elsewhere {
		return nil
	}
	for f := range d.frames(scope) {
		if _, brought := f.imported(base); brought || f.open() {
			return nil
		}
		if list := containers(f.declared(base)); len(list) > 0 {
			return list
		}
		if len(d.bases(f.owner, f.at)) > 0 {
			return nil // The base may itself be a member from a base.
		}
	}
	return nil
}

// complete reports a holder whose text shows all its members and bases. Other
// files can add to a namespace, and an extension or a forward declaration only
// refers to its type.
func (d *document) complete(i int) bool {
	u := d.unit
	switch u.file.Lang {
	case "cpp":
		return u.nodes[i].Kind != "namespace_definition" && u.field(i, "body") > 0
	case "swift":
		return !u.extends(i)
	}
	return true
}

// extends reports a Swift extension, which names a type instead of declaring one.
func (u *unit) extends(i int) bool {
	name := u.field(i, "name")
	return u.nodes[i].Kind == "class_declaration" && name > 0 && u.nodes[name].Kind == "user_type"
}

// bases names what a scope takes members from, as it is written. at is what
// stands in the scope: in Ruby a method there has another self than the body.
func (d *document) bases(scope, at int) []string {
	u, clauses := d.unit, holdings[d.unit.file.Lang].bases
	if clauses == "" || scope <= 0 {
		return nil
	}
	n := u.nodes[scope]
	if _, unnamed := d.unnamed[scope]; unnamed {
		switch n.Kind {
		case "class_body":
			if created := u.field(n.Parent, "type"); created > 0 {
				return u.leaves(created)
			}
			return nil // An enum constant extends the enum around it.
		case "template_body":
			return []string{elsewhere}
		}
	}
	b := d.definitions[scope]
	if has("function macro", b.kind) {
		return u.receiverBases(scope, b.name)
	}
	var list []string
	if n.Damage&(callform.Header|callform.Split) != 0 {
		list = append(list, elsewhere) // What could not be read may name a base.
	}
	if u.file.Lang == "swift" && u.extends(scope) {
		list = append(list, u.leaves(u.field(scope, "name"))...)
	}
	// Methods in a Ruby module or block belong to a class that is not known here.
	// A Groovy closure with functions is the body of a form that was not read.
	switch inside := u.nodes[at].Kind; u.file.Lang {
	case "ruby":
		if has("module do_block", n.Kind) && has("method singleton_method", inside) {
			list = append(list, elsewhere)
		}
	case "groovy":
		if n.Kind == "closure" && has("function_definition function_declaration", inside) {
			list = append(list, elsewhere)
		}
	}
	return append(list, u.written(scope, clauses)...)
}

// receiverBases names the type of a function that is written outside of it.
func (u *unit) receiverBases(i int, name string) []string {
	switch u.file.Lang {
	case "cpp":
		if cut := strings.LastIndex(name, "::"); cut >= 0 {
			return []string{name[:cut]}
		}
	case "kotlin", "ruby":
		if receiver, ok := u.writtenReceiver(i); ok {
			return []string{receiver}
		}
	}
	return nil
}

// written lists the names in the clauses of a holder and at the top of its body.
func (u *unit) written(i int, clauses string) []string {
	var list []string
	for j := u.first[i]; j != 0; j = u.next[j] {
		switch n := u.nodes[j]; {
		case has(clauses, n.Kind) || has(clauses, n.Field):
			list = append(list, u.leaves(j)...)
		case n.Kind == "modifier" && u.raw(j) == "partial":
			list = append(list, elsewhere)
		case u.file.Lang == "ruby" && n.Kind == "call" && u.first[j] > 0 && has("include prepend extend", u.raw(u.first[j])):
			list = append(list, u.leaves(u.next[u.first[j]])...)
		case n.Field == "body" || has("template_body body_statement", n.Kind):
			list = append(list, u.written(j, clauses)...)
		}
	}
	return list
}

// leaves lists the names in a type, without the arguments that it is given.
func (u *unit) leaves(i int) []string {
	if u.first[i] == 0 {
		return []string{u.raw(i)}
	}
	var list []string
	for j := u.first[i]; j != 0; j = u.next[j] {
		if !has("access_specifier value_arguments arguments argument_list type_arguments type_argument_list template_argument_list", u.nodes[j].Kind) {
			list = append(list, u.leaves(j)...)
		}
	}
	if list == nil {
		return []string{elsewhere}
	}
	return list
}
