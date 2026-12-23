package graph

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"iter"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

//go:embed provider_reserved.json
var providerReservedContractJSON []byte

type providerReservedContract struct {
	ContractVersion int                                 `json:"contract_version"`
	Providers       map[string]providerReservedWordSpec `json:"providers"`
}

type providerReservedWordSpec struct {
	Authority string   `json:"authority"`
	Reason    string   `json:"reason"`
	Reserved  []string `json:"reserved"`
}

// Vocabulary is expressed in named CST kinds. Punctuation and implicit exits
// are interpreted against original byte ranges, never via SQL rewriting.
type descriptor struct {
	functions, calls, containers string
	tail                         bool
	construct                    string
	scope                        profile
	names                        namePolicy
	module                       moduleIdentity
}

// moduleIdentity is how a language names the module an import refers to.
type moduleIdentity uint8

const (
	// pathModule is the file's own dotted path.
	pathModule moduleIdentity = iota
	// goDirectory is the directory all of a package's files share.
	goDirectory
	// pythonLayout is a path beneath the package layout; any file can also
	// rebind another module.
	pythonLayout
	// declaredPackage is a name written anywhere in the source, so a file
	// that was not analyzed could declare any package.
	declaredPackage
	// headerPackage is a declared name that the file's header alone proves.
	headerPackage
)

func moduleIdentityOf(lang string) moduleIdentity { return providers[lang].module }

func (m moduleIdentity) declared() bool { return m == declaredPackage || m == headerPackage }

var providerReserved = map[string]map[string]bool{}

func init() {
	var contract providerReservedContract
	if err := json.Unmarshal(providerReservedContractJSON, &contract); err != nil {
		panic(fmt.Sprintf("decode provider_reserved.json: %v", err))
	}
	if contract.ContractVersion != 1 {
		panic(fmt.Sprintf("unsupported provider_reserved.json contract_version %d", contract.ContractVersion))
	}
	for lang, spec := range contract.Providers {
		if _, ok := providers[lang]; !ok {
			panic(fmt.Sprintf("provider_reserved.json references unknown provider %q", lang))
		}
		if spec.Authority == "" || len(spec.Reserved) == 0 {
			panic(fmt.Sprintf("provider_reserved.json entry %q missing authority or reserved words", lang))
		}
		set := make(map[string]bool, len(spec.Reserved))
		for _, w := range spec.Reserved {
			set[w] = true
		}
		providerReserved[lang] = set
	}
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
	"apex":       {"method_declaration constructor_declaration", "method_invocation", "class_declaration", false, "static_method", specialized, nameCaseInsensitive, pathModule},
	"bash":       {"function_definition", "command", "", false, "literal_function", specialized, nameSyntaxOnly, pathModule},
	"c":          {"function_definition", "call_expression", "", false, "translation_unit", lexical, nameC, pathModule},
	"c_sharp":    {"method_declaration local_function_statement lambda_expression", "invocation_expression", "class_declaration namespace_declaration", false, "using_alias", specialized, nameSyntaxOnly, declaredPackage},
	"cairo":      {"function_definition function_item", "call_expression function_call", "mod_item", true, "module_use", lexical, nameSyntaxOnly, pathModule},
	"circom":     {"template_definition function_definition template_declaration", "call_expression function_call", "", false, "template_input", specialized, nameSyntaxOnly, pathModule},
	"clojure":    {"", "list_lit", "", true, "namespace_alias", specialized, nameSyntaxOnly, declaredPackage},
	"commonlisp": {"", "list_lit", "", true, "labels", specialized, nameCaseInsensitive, declaredPackage},
	"cpp":        {"function_definition lambda_expression", "call_expression", "namespace_definition class_specifier", false, "namespace_overload", specialized, nameSyntaxOnly, declaredPackage},
	"dart":       {"function_signature method_signature lambda_expression", "selector invocation_expression", "class_definition", true, "prefixed_import", specialized, nameLeadingUnderscore, pathModule},
	"dockerfile": {construct: "stage", scope: structural, names: nameSyntaxOnly},
	"elixir":     {"", "call", "", true, "pipeline", specialized, nameElixir, declaredPackage},
	"go":         {"function_declaration method_declaration func_literal", "call_expression", "", false, "package_alias", lexical, nameGo, goDirectory},
	"groovy":     {"function_definition method_declaration", "function_call method_invocation", "class_definition", false, "class_call", specialized, nameSyntaxOnly, declaredPackage},
	"hack":       {"function_declaration method_declaration anonymous_function", "call_expression", "class_declaration namespace_declaration", false, "namespace_static", specialized, nameSyntaxOnly, declaredPackage},
	"hcl":        {construct: "local_traversal", scope: structural, names: nameSyntaxOnly},
	"html":       {construct: "label_control", scope: structural, names: nameSyntaxOnly},
	"java":       {functions: "method_declaration constructor_declaration lambda_expression", calls: "method_invocation", containers: "class_declaration interface_declaration", construct: "static_import", scope: specialized, names: nameSyntaxOnly, module: headerPackage},
	"javascript": web,
	"json":       {construct: "json_pointer", scope: structural, names: nameSyntaxOnly},
	"jsonnet":    {"bind", "functioncall", "", true, "local_function", specialized, nameSyntaxOnly, pathModule},
	"julia":      {"function_definition short_function_definition", "call_expression", "module_definition", true, "module_method", specialized, nameSyntaxOnly, declaredPackage},
	"kotlin":     {"function_declaration lambda_literal", "call_expression", "class_declaration object_declaration", false, "import_alias", specialized, nameSyntaxOnly, headerPackage},
	"lua":        {"function_declaration function_definition", "function_call", "", false, "captured_function", specialized, nameSyntaxOnly, pathModule},
	"move":       {"function_declaration", "call_expression dot_expression indirect_call_expression", "module_declaration", true, "module_address", specialized, nameSyntaxOnly, declaredPackage},
	"ocaml":      {"let_binding fun_expression", "application_expression", "module_definition", true, "module_alias", specialized, nameOCaml, pathModule},
	"perl":       {"subroutine_declaration_statement subroutine_declaration", "function_call_expression ambiguous_function_call_expression method_call_expression coderef_call_expression", "package_statement", true, "package_subroutine", specialized, nameSyntaxOnly, declaredPackage},
	"php":        {"function_definition method_declaration anonymous_function arrow_function", "function_call_expression member_call_expression scoped_call_expression", "class_declaration namespace_definition", false, "function_alias", specialized, nameCaseInsensitive, declaredPackage},
	"powershell": {"function_statement", "command invokation_expression", "", false, "literal_function", specialized, nameCaseInsensitive, pathModule},
	"promql":     {"", "function_call call", "", false, "range_selector", specialized, nameUnsupported, pathModule},
	"proto":      {construct: "imported_message", scope: structural, names: nameSyntaxOnly},
	"python":     {functions: "function_definition lambda", calls: "call", containers: "class_definition", construct: "from_import", scope: lexical, names: nameLeadingUnderscore, module: pythonLayout},
	"ql":         {"classlessPredicate predicateDefinition", "call_or_unqual_agg_expr qualified_expr", "class", false, "predicate_arity", specialized, nameSyntaxOnly, pathModule},
	"r":          {"function_definition", "call", "", true, "closure", specialized, nameSyntaxOnly, pathModule},
	"ruby":       {"method singleton_method lambda", "call", "class module", true, "singleton", specialized, nameFirstCase, pathModule},
	"rust":       {"function_item closure_expression", "call_expression", "mod_item impl_item", true, "module_use", lexical, nameSyntaxOnly, pathModule},
	"scala":      {"function_definition lambda_expression", "call_expression", "class_definition object_definition", true, "renamed_import", specialized, nameSyntaxOnly, declaredPackage},
	"scheme":     {"", "list", "", true, "letrec", specialized, nameSyntaxOnly, declaredPackage},
	"solidity":   {"function_definition constructor_definition", "call_expression", "contract_declaration library_declaration", false, "library_call", specialized, nameSyntaxOnly, pathModule},
	"swift":      {"function_declaration lambda_literal", "call_expression", "class_declaration", true, "argument_label", specialized, nameSyntaxOnly, declaredPackage},
	"typescript": web,
	"vue":        {functions: web.functions, calls: web.calls, containers: web.containers, construct: "script_setup", scope: specialized, names: web.names},
	"xml":        {construct: "namespace", scope: structural, names: nameXML},
	"yaml":       {construct: "anchor", scope: structural, names: nameSyntaxOnly},
}
var web = descriptor{functions: "function_declaration method_definition arrow_function function_expression generator_function_declaration", calls: "call_expression new_expression", containers: "class_declaration", construct: "named_import", scope: lexical, names: nameJS}

// specialForms names, per grammar whose call node kind is a general form
// container (list, list_lit, call), the special forms that are syntax rather
// than callable procedures.
var specialForms = map[string]string{
	"clojure":    "ns def defn defun labels letrec quote lambda",
	"commonlisp": "block case ccase cond ctypecase declare defmacro defpackage defparameter defun defvar destructuring-bind do do* dolist dotimes ecase etypecase eval-when flet function if in-package labels lambda let let* locally macrolet multiple-value-bind progn quote return-from setq symbol-macrolet tagbody the typecase unless when",
	"elixir":     "def defp defmodule alias import quote",
	"r":          "quote substitute expression",
	"scheme":     "define define-syntax define-values define-record-type define-library lambda case-lambda let let* letrec letrec* let-values let*-values let-syntax letrec-syntax parameterize guard do cond case if when unless begin and or set! quote quasiquote unquote unquote-splicing syntax-rules import export include include-ci cond-expand",
}

// SpecialForms lists a grammar's special forms.
func SpecialForms(lang string) iter.Seq[string] { return strings.FieldsSeq(specialForms[lang]) }

func specialForm(lang, name string) bool {
	for form := range SpecialForms(lang) {
		if form == name {
			return true
		}
	}
	return false
}

// unboundImports names, per grammar, the import forms of its language that
// bind no names in the graph, so calls through them stay in unresolved_calls.
var unboundImports = map[string][]string{
	"bash":       {"wildcard"},
	"c_sharp":    {"module", "wildcard"},
	"circom":     {"wildcard"},
	"clojure":    {"wildcard"},
	"commonlisp": {"wildcard"},
	"cpp":        {"module", "wildcard"},
	"dart":       {"wildcard"},
	"elixir":     {"wildcard"},
	"go":         {"wildcard"},
	"groovy":     {"module", "wildcard"},
	"hack":       {"module"},
	"java":       {"module", "wildcard"},
	"jsonnet":    {"module"},
	"julia":      {"module", "wildcard"},
	"kotlin":     {"module", "wildcard"},
	"lua":        {"module"},
	"move":       {"module"},
	"ocaml":      {"module", "wildcard"},
	"perl":       {"module"},
	"php":        {"module"},
	"powershell": {"wildcard"},
	"python":     {"wildcard"},
	"ql":         {"module", "wildcard"},
	"r":          {"wildcard"},
	"ruby":       {"module", "wildcard"},
	"rust":       {"wildcard"},
	"scala":      {"module", "wildcard"},
	"scheme":     {"module", "wildcard"},
	"solidity":   {"module", "wildcard"},
	"swift":      {"module", "wildcard"},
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
	if forms := unboundImports[lang]; rel == "imports" && status != relation.SupportInapplicable && len(forms) > 0 {
		return construct, relation.SupportPartial, ImportReason(forms)
	}
	return construct, status, reason
}

// enumerated is a relation's support from the grammar's construct
// enumeration alone, before unbound import forms are counted.
func enumerated(lang, rel string) (string, string, string) {
	d := providers[lang]
	if rel == packageRelation {
		if p, ok := packageProviders[lang]; ok {
			return p.construct, relation.SupportPartial, p.scope
		}
		return "package_identity", relation.SupportPartial, "no package evidence provider"
	}
	if rel == "nodes" {
		return "syntax", relation.SupportSupported, ""
	}
	if d.labelEdits() && rel == "definitions" {
		return d.construct, relation.SupportSupported, ""
	}
	if d.construct == "imported_message" && rel == "imports" {
		return d.construct, relation.SupportSupported, ""
	}
	if d.labelEdits() && rel == "imports" {
		return d.construct, relation.SupportInapplicable, "no imports"
	}
	if d.scope == structural && has("calls unresolved_calls call_candidates parameters arguments returns", rel) {
		return d.construct, relation.SupportInapplicable, "no ordinary callable model"
	}
	if d.scope == lexical && has("calls unresolved_calls call_candidates definitions imports", rel) {
		return d.construct, relation.SupportSupported, ""
	}
	if d.scope == structural && has("refs edges", rel) {
		return d.construct, relation.SupportSupported, ""
	}
	return d.construct, relation.SupportPartial, "incomplete construct enumeration"
}

func capabilities(r rows) {
	for _, lang := range slices.Sorted(maps.Keys(providers)) {
		for _, rel := range semantic {
			construct, status, reason := capability(lang, rel)
			r.add("capabilities", lang, rel, construct, status, nullable(reason))
		}
	}
}
func (a *analysis) recordScope(file File, root Node, id string, direct, directImports bool) {
	for _, rel := range semantic {
		if directImports && rel == "imports" {
			continue
		}
		a.recordScopeFor(file, rel, root, id, direct)
	}
}

func (a *analysis) recordScopeFor(file File, rel string, root Node, id string, direct bool) {
	if direct && has("definitions calls imports unresolved_calls call_candidates", rel) {
		return
	}
	// A call through an unbound import form is recorded in
	// unresolved_calls, so those forms need no file-wide gap.
	if _, status, _ := enumerated(file.Lang, rel); status == relation.SupportPartial && a.request[rel] {
		a.gap(file, rel, "partial_provider", "resolution", int64(root.Line), int64(root.Column), id)
	}
}
