package graph

// incompatibleCase proves only a local shape contradiction. Keep the
// invocation (and any effects) in the review set. No type names, protocols
// or potentially shadowed builtins are evaluated.
func (caller *document) incompatibleCase(b binding, args []int, value int) bool {
	d := b.doc
	if caller.unit.file.Lang != "python" || d.unit.file.Lang != "python" || len(args) != 1 || len(d.parameters[b.index]) != 1 {
		return false
	}
	actual := caller.unit.nodes[args[0]].Kind
	param := d.parameters[b.index][0]
	if !has("dictionary list tuple", actual) || d.unit.nodes[param].Kind != "identifier" {
		return false
	}
	// The match must read the unchanged parameter on entry. Earlier case
	// captures, a decorator, a guard or another assignment could change it.
	if d.unit.nodes[b.index].Kind != "function_definition" || d.unit.nodes[b.index].Parent < 0 || d.unit.nodes[d.unit.nodes[b.index].Parent].Kind == "decorated_definition" {
		return false
	}
	named := func(i int, kind string) bool { return i > 0 && d.unit.nodes[i].Kind == kind }
	body := d.unit.field(b.index, "body")
	if !named(body, "block") {
		return false
	}
	match := d.unit.first[body]
	if !named(match, "match_statement") {
		return false
	}
	subject := d.unit.first[match]
	if !named(subject, "identifier") || d.unit.name(subject) != d.unit.name(param) {
		return false
	}
	cases := d.unit.next[subject]
	if !named(cases, "block") || d.unit.next[cases] != 0 {
		return false
	}
	clause := d.unit.first[cases]
	if !named(clause, "case_clause") {
		return false
	}
	pat := d.unit.first[clause]
	if !named(pat, "case_pattern") {
		return false
	}
	arm := d.unit.next[pat]
	if !named(arm, "block") || !named(d.unit.first[arm], "return_statement") || d.unit.nodes[value].Parent != d.unit.first[arm] {
		return false
	}
	shape := d.unit.first[pat]
	if shape == 0 || d.unit.next[shape] != 0 {
		return false
	}
	switch d.unit.nodes[shape].Kind {
	case "dict_pattern":
		return actual == "list" || actual == "tuple"
	case "list_pattern":
		return actual == "dictionary"
	}
	return false
}
