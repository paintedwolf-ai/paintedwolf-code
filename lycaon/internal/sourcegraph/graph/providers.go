package graph

import (
	"maps"
	"slices"
	"strings"
)

// Vocabulary is expressed in named CST kinds. Punctuation and implicit exits
// are interpreted against original byte ranges, never via SQL rewriting.
type descriptor struct {
	functions, calls, containers string
	tail                         bool
	construct                    string
	scope                        profile
}

func (d descriptor) function(kind string) bool  { return has(d.functions, kind) }
func (d descriptor) call(kind string) bool      { return has(d.calls, kind) }
func (d descriptor) container(kind string) bool { return has(d.containers, kind) }
func has(names, kind string) bool {
	for word := range strings.FieldsSeq(names) {
		if word == kind {
			return true
		}
	}
	return false
}

type profile uint8

const (
	specialized profile = iota
	lexical
	structural
)

var providers = map[string]descriptor{
	"apex":       {"method_declaration constructor_declaration", "method_invocation", "class_declaration", false, "static_method", specialized},
	"bash":       {"function_definition", "command", "", false, "literal_function", specialized},
	"c":          {"function_definition", "call_expression", "", false, "translation_unit", lexical},
	"c_sharp":    {"method_declaration local_function_statement lambda_expression", "invocation_expression", "class_declaration namespace_declaration", false, "using_alias", specialized},
	"cairo":      {"function_definition function_item", "call_expression function_call", "mod_item", true, "module_use", lexical},
	"circom":     {"template_definition function_definition template_declaration", "call_expression function_call", "", false, "template_input", specialized},
	"clojure":    {"", "list_lit", "", true, "namespace_alias", specialized},
	"commonlisp": {"", "list_lit", "", true, "labels", specialized},
	"cpp":        {"function_definition lambda_expression", "call_expression", "namespace_definition class_specifier", false, "namespace_overload", specialized},
	"dart":       {"function_signature method_signature lambda_expression", "selector invocation_expression", "class_definition", true, "prefixed_import", specialized},
	"dockerfile": {construct: "stage", scope: structural},
	"elixir":     {"", "call", "", true, "pipeline", specialized},
	"go":         {"function_declaration method_declaration func_literal", "call_expression", "", false, "package_alias", lexical},
	"groovy":     {"function_definition method_declaration", "function_call method_invocation", "class_definition", false, "class_call", specialized},
	"hack":       {"function_declaration method_declaration anonymous_function", "call_expression", "class_declaration namespace_declaration", false, "namespace_static", specialized},
	"hcl":        {construct: "local_traversal", scope: structural},
	"html":       {construct: "label_control", scope: structural},
	"java":       {"method_declaration constructor_declaration lambda_expression", "method_invocation", "class_declaration interface_declaration", false, "static_import", specialized},
	"javascript": web,
	"json":       {construct: "json_pointer", scope: structural},
	"jsonnet":    {"bind", "functioncall", "", true, "local_function", specialized},
	"julia":      {"function_definition short_function_definition", "call_expression", "module_definition", true, "module_method", specialized},
	"kotlin":     {"function_declaration lambda_literal", "call_expression", "class_declaration object_declaration", false, "import_alias", specialized},
	"lua":        {"function_declaration function_definition", "function_call", "", false, "captured_function", specialized},
	"move":       {"function_declaration", "call_expression dot_expression indirect_call_expression", "module_declaration", true, "module_address", specialized},
	"ocaml":      {"let_binding fun_expression", "application_expression", "module_definition", true, "module_alias", specialized},
	"perl":       {"subroutine_declaration_statement subroutine_declaration", "function_call_expression ambiguous_function_call_expression method_call_expression coderef_call_expression", "package_statement", true, "package_subroutine", specialized},
	"php":        {"function_definition method_declaration anonymous_function arrow_function", "function_call_expression member_call_expression scoped_call_expression", "class_declaration namespace_definition", false, "function_alias", specialized},
	"powershell": {"function_statement", "command invokation_expression", "", false, "literal_function", specialized},
	"promql":     {"", "function_call call", "", false, "range_selector", specialized},
	"proto":      {construct: "imported_message", scope: structural},
	"python":     {"function_definition lambda", "call", "class_definition", false, "from_import", lexical},
	"ql":         {"classlessPredicate predicateDefinition", "call_or_unqual_agg_expr qualified_expr", "class", false, "predicate_arity", specialized},
	"r":          {"function_definition", "call", "", true, "closure", specialized},
	"ruby":       {"method singleton_method lambda", "call", "class module", true, "singleton", specialized},
	"rust":       {"function_item closure_expression", "call_expression", "mod_item impl_item", true, "module_use", lexical},
	"scala":      {"function_definition lambda_expression", "call_expression", "class_definition object_definition", true, "renamed_import", specialized},
	"scheme":     {"", "list", "", true, "letrec", specialized},
	"solidity":   {"function_definition constructor_definition", "call_expression", "contract_declaration library_declaration", false, "library_call", specialized},
	"swift":      {"function_declaration lambda_literal", "call_expression", "class_declaration", true, "argument_label", specialized},
	"typescript": web,
	"vue":        {web.functions, web.calls, web.containers, false, "script_setup", specialized},
	"xml":        {construct: "namespace", scope: structural},
	"yaml":       {construct: "anchor", scope: structural},
}
var web = descriptor{"function_declaration method_definition arrow_function function_expression generator_function_declaration", "call_expression new_expression", "class_declaration", false, "named_import", lexical}

// specialForms names, per grammar whose call node kind is a general form
// container (list, list_lit, call), the special forms that are syntax rather
// than callable procedures.
var specialForms = map[string]string{
	"clojure":    "ns def defn defun labels letrec quote lambda",
	"commonlisp": "ns def defn defun labels letrec quote lambda",
	"elixir":     "def defp defmodule alias import quote",
	"r":          "quote substitute expression",
	"scheme":     "define define-syntax define-values define-record-type define-library lambda case-lambda let let* letrec letrec* let-values let*-values let-syntax letrec-syntax parameterize guard do cond case if when unless begin and or set! quote quasiquote unquote unquote-splicing syntax-rules import export include include-ci cond-expand",
}

func specialForm(lang, name string) bool { return has(specialForms[lang], name) }

// SpecialForms returns the registered special forms for lang that are syntax
// rather than callable procedures.
func SpecialForms(lang string) []string { return strings.Fields(specialForms[lang]) }

// unboundImports names, per grammar, the import forms of its language that
// bind no names in the graph, so calls through them stay in unresolved_calls.
var unboundImports = map[string][]string{
	"bash":       {"wildcard"},
	"c_sharp":    {"module", "wildcard"},
	"cairo":      {"module", "named"},
	"circom":     {"wildcard"},
	"clojure":    {"wildcard"},
	"commonlisp": {"named", "wildcard"},
	"cpp":        {"module", "named", "wildcard"},
	"dart":       {"wildcard"},
	"elixir":     {"wildcard"},
	"go":         {"wildcard"},
	"groovy":     {"module", "named", "wildcard"},
	"hack":       {"module", "named"},
	"java":       {"module", "wildcard"},
	"jsonnet":    {"module"},
	"julia":      {"module", "named", "wildcard"},
	"kotlin":     {"module", "wildcard"},
	"lua":        {"module"},
	"move":       {"module", "named"},
	"ocaml":      {"module", "wildcard"},
	"perl":       {"module", "named"},
	"php":        {"module"},
	"powershell": {"wildcard"},
	"python":     {"wildcard"},
	"ql":         {"module", "wildcard"},
	"r":          {"wildcard"},
	"ruby":       {"module", "wildcard"},
	"rust":       {"module", "named", "wildcard"},
	"scala":      {"module", "named", "wildcard"},
	"scheme":     {"module", "named", "wildcard"},
	"solidity":   {"module", "named", "wildcard"},
	"swift":      {"module", "named", "wildcard"},
	"vue":        {"module", "named"},
}

// ImportReason is the registry reason for imports in a grammar whose
// listed import forms bind no names.
func ImportReason(forms []string) string {
	return "unbound import forms: " + strings.Join(forms, " ")
}

// Every observable capability and coverage fallback comes from this registry.
func capability(lang, rel string) (string, string, string) {
	construct, status, reason := enumerated(lang, rel)
	if forms := unboundImports[lang]; rel == "imports" && status != "inapplicable" && len(forms) > 0 {
		return construct, "partial", ImportReason(forms)
	}
	return construct, status, reason
}

// enumerated is a relation's support from the grammar's construct
// enumeration alone, before unbound import forms are counted.
func enumerated(lang, rel string) (string, string, string) {
	d := providers[lang]
	if rel == packageRelation {
		if p, ok := packageProviders[lang]; ok {
			return p.construct, "partial", p.scope
		}
		return "package_identity", "partial", "no package evidence provider"
	}
	if rel == "nodes" {
		return "syntax", "supported", ""
	}
	if d.labelEdits() && rel == "definitions" {
		return d.construct, "supported", ""
	}
	if d.construct == "imported_message" && rel == "imports" {
		return d.construct, "supported", ""
	}
	if d.labelEdits() && rel == "imports" {
		return d.construct, "inapplicable", "no imports"
	}
	if d.scope == structural && has("calls unresolved_calls call_candidates parameters arguments returns", rel) {
		return d.construct, "inapplicable", "no ordinary callable model"
	}
	if d.scope == lexical && has("calls unresolved_calls call_candidates definitions imports", rel) {
		return d.construct, "supported", ""
	}
	if d.scope == structural && has("refs edges", rel) {
		return d.construct, "supported", ""
	}
	return d.construct, "partial", "incomplete construct enumeration"
}

func capabilities(r rows) {
	for _, lang := range slices.Sorted(maps.Keys(providers)) {
		for _, rel := range semantic {
			construct, status, reason := capability(lang, rel)
			r.add("capabilities", lang, rel, construct, status, nullable(reason))
		}
	}
}
func (a *analysis) recordScope(file File, root Node, id string, direct bool) {
	for _, rel := range semantic {
		if direct && has("definitions calls imports unresolved_calls call_candidates", rel) {
			continue
		}
		// A call through an unbound import form is recorded in
		// unresolved_calls, so those forms need no file-wide gap.
		if _, status, _ := enumerated(file.Lang, rel); status == "partial" && a.request[rel] {
			a.gap(file, rel, "partial_provider", "resolution", int64(root.Line), int64(root.Column), id)
		}
	}
}
