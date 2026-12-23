package relationtest

import "slices"

// Reason is one value of unresolved_calls.reason and its meaning.
type Reason struct{ Name, Meaning string }

var unresolvedReasons = []Reason{
	{"dynamic_receiver", "A member call whose receiver is a run-time value: a variable, the current instance, an element, a call result or a name bound to a parameter or local value. It is never looked up by member name."},
	{"dynamic_dispatch", "The callee is a computed expression, not a name or member path."},
	{"shadowed_binding", "The callee name is rebound in its scope before the call."},
	{"unresolved_target", "No declaration or import binds the callee or receiver name in scope."},
	{"lexical_binding", "A local declaration binds the name, but no candidate accepts the call's arguments."},
	{"conflicting_binding", "The name is both imported and declared in the same scope."},
	{"wildcard_import", "A wildcard import in scope could supply the name."},
	{"import_binding", "The name is imported, but the indexed origin has no unique exported callable of that name."},
	{"ambiguous_import", "The imported module is missing, has several origins or belongs to an incomplete index."},
	{"ambiguous_module", "The import specifier resolves to no module or to several."},
	{"origin_left_out", "The module, package or directory set is uncertain because the inventory is partial or one or more files were left out."},
	{"outside_scope", "The module, package or directory set could include files outside the path prefix, and no whole-inventory export index was available."},
	{"conflicting_export", "A reexported name is also declared directly by a module on the chain."},
	{"reexport_limit", "The reexport chain is longer than the candidate limit."},
	{"unproven_submodule", "The member of an imported package names a submodule that is not proven imported, or that has no unique exported function of that name."},
	{"incomplete_package", "A package-level name was read while the package or module index was incomplete."},
	{"static_member", "A member of a declared class or module that is not exactly one function."},
	{"template_scope", "A template event handler, resolved against the component instance rather than the module."},
	{"unknown_callable", "The only candidate is not a function."},
	{"ambiguous_target", "Several candidates remain, all listed in call_candidates."},
	{"candidate_overflow", "More candidates exist than call_candidates retains."},
	{"candidate_budget", "The file's candidate budget was exhausted before every candidate was retained."},
}

// UnresolvedReasons returns a copy of the unresolved_calls.reason vocabulary.
// Each site has exactly one reason, derived from syntax and binding facts.
func UnresolvedReasons() []Reason {
	return slices.Clone(unresolvedReasons)
}
