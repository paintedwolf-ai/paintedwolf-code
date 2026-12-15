package graph

// incompatibleCase proves only a local shape contradiction. Keep the
// invocation (and any effects) in the review set. No type names, protocols
// or potentially shadowed builtins are evaluated.
func (caller *document) incompatibleCase(b binding, args []int, value int) bool {
	d := b.doc
	if caller.file.Lang != "python" || d.file.Lang != "python" || len(args) != 1 || len(d.parameters[b.index]) != 1 {
		return false
	}
	actual := caller.nodes[args[0]].Kind
	param := d.parameters[b.index][0]
	if !has("dictionary list tuple", actual) || d.nodes[param].Kind != "identifier" {
		return false
	}
	// The match must read the unchanged parameter on entry. Earlier case
	// captures, a decorator, a guard or another assignment could change it.
	if d.nodes[b.index].Kind != "function_definition" || d.nodes[b.index].Parent < 0 || d.nodes[d.nodes[b.index].Parent].Kind == "decorated_definition" {
		return false
	}
	named := func(i int, kind string) bool { return i > 0 && d.nodes[i].Kind == kind }
	body := d.field(b.index, "body")
	if !named(body, "block") {
		return false
	}
	match := d.first[body]
	if !named(match, "match_statement") {
		return false
	}
	subject := d.first[match]
	if !named(subject, "identifier") || d.name(subject) != d.name(param) {
		return false
	}
	cases := d.next[subject]
	if !named(cases, "block") || d.next[cases] != 0 {
		return false
	}
	clause := d.first[cases]
	if !named(clause, "case_clause") {
		return false
	}
	pat := d.first[clause]
	if !named(pat, "case_pattern") {
		return false
	}
	arm := d.next[pat]
	if !named(arm, "block") || !named(d.first[arm], "return_statement") || d.nodes[value].Parent != d.first[arm] {
		return false
	}
	shape := d.first[pat]
	if shape == 0 || d.next[shape] != 0 {
		return false
	}
	switch d.nodes[shape].Kind {
	case "dict_pattern":
		return actual == "list" || actual == "tuple"
	case "list_pattern":
		return actual == "dictionary"
	}
	return false
}
