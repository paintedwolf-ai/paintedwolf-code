package graph

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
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
	functions, calls string
	tail             bool
	construct        string
	scope            profile
	names            namePolicy
	module           moduleIdentity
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

func (d descriptor) function(kind string) bool { return has(d.functions, kind) }
func (d descriptor) call(kind string) bool     { return has(d.calls, kind) }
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
	"apex":       {"method_declaration constructor_declaration", "method_invocation object_creation_expression", false, "static_method", specialized, nameCaseInsensitive, pathModule},
	"bash":       {"function_definition", "command", false, "literal_function", specialized, nameSyntaxOnly, pathModule},
	"c":          {"function_definition", "call_expression", false, "translation_unit", lexical, nameC, pathModule},
	"c_sharp":    {"method_declaration local_function_statement lambda_expression", "invocation_expression object_creation_expression", false, "using_alias", specialized, nameSyntaxOnly, declaredPackage},
	"cairo":      {"function_definition function_item", "call_expression function_call", true, "module_use", lexical, nameSyntaxOnly, pathModule},
	"circom":     {"template_definition function_definition template_declaration", "call_expression function_call", false, "template_input", specialized, nameSyntaxOnly, pathModule},
	"clojure":    {"", "list_lit", true, "namespace_alias", specialized, nameSyntaxOnly, declaredPackage},
	"commonlisp": {"", "list_lit", true, "labels", specialized, nameCaseInsensitive, declaredPackage},
	"cpp":        {"function_definition lambda_expression", "call_expression new_expression", false, "namespace_overload", specialized, nameSyntaxOnly, declaredPackage},
	"dart":       {"function_signature method_signature lambda_expression", "selector invocation_expression new_expression", true, "prefixed_import", specialized, nameLeadingUnderscore, pathModule},
	"dockerfile": {construct: "stage", scope: structural, names: nameSyntaxOnly},
	"elixir":     {"", "call", true, "pipeline", specialized, nameElixir, declaredPackage},
	"go":         {"function_declaration method_declaration func_literal", "call_expression", false, "package_alias", lexical, nameGo, goDirectory},
	"groovy":     {"function_definition method_declaration", "function_call method_invocation", false, "class_call", specialized, nameSyntaxOnly, declaredPackage},
	"hack":       {"function_declaration method_declaration anonymous_function", "call_expression new_expression", false, "namespace_static", specialized, nameSyntaxOnly, declaredPackage},
	"hcl":        {construct: "local_traversal", scope: structural, names: nameSyntaxOnly},
	"html":       {construct: "label_control", scope: structural, names: nameSyntaxOnly},
	"java":       {functions: "method_declaration constructor_declaration lambda_expression", calls: "method_invocation object_creation_expression", construct: "static_import", scope: specialized, names: nameSyntaxOnly, module: headerPackage},
	"javascript": web,
	"json":       {construct: "json_pointer", scope: structural, names: nameSyntaxOnly},
	"jsonnet":    {"bind", "functioncall", true, "local_function", specialized, nameSyntaxOnly, pathModule},
	"julia":      {"function_definition short_function_definition", "call_expression macrocall_expression", true, "module_method", specialized, nameSyntaxOnly, declaredPackage},
	"kotlin":     {"function_declaration lambda_literal", "call_expression", false, "import_alias", specialized, nameSyntaxOnly, headerPackage},
	"lua":        {"function_declaration function_definition", "function_call", false, "captured_function", specialized, nameSyntaxOnly, pathModule},
	"move":       {"function_declaration", "call_expression dot_expression indirect_call_expression", true, "module_address", specialized, nameSyntaxOnly, declaredPackage},
	"ocaml":      {"let_binding fun_expression", "application_expression", true, "module_alias", specialized, nameOCaml, pathModule},
	"perl":       {"subroutine_declaration_statement subroutine_declaration", "function_call_expression ambiguous_function_call_expression method_call_expression coderef_call_expression", true, "package_subroutine", specialized, nameSyntaxOnly, declaredPackage},
	"php":        {"function_definition method_declaration anonymous_function arrow_function", "function_call_expression member_call_expression scoped_call_expression nullsafe_member_call_expression object_creation_expression", false, "function_alias", specialized, nameCaseInsensitive, declaredPackage},
	"powershell": {"function_statement", "command invokation_expression", false, "literal_function", specialized, nameCaseInsensitive, pathModule},
	"promql":     {"", "function_call call", false, "range_selector", specialized, nameUnsupported, pathModule},
	"proto":      {construct: "imported_message", scope: structural, names: nameSyntaxOnly},
	"python":     {functions: "function_definition lambda", calls: "call", construct: "from_import", scope: lexical, names: nameLeadingUnderscore, module: pythonLayout},
	"ql":         {"classlessPredicate memberPredicate", "call_or_unqual_agg_expr qualified_expr", false, "predicate_arity", specialized, nameSyntaxOnly, pathModule},
	"r":          {"function_definition", "call", true, "closure", specialized, nameSyntaxOnly, pathModule},
	"ruby":       {"method singleton_method lambda", "call", true, "singleton", specialized, nameFirstCase, pathModule},
	"rust":       {"function_item closure_expression", "call_expression macro_invocation", true, "module_use", lexical, nameSyntaxOnly, pathModule},
	"scala":      {"function_definition lambda_expression", "call_expression instance_expression", true, "renamed_import", specialized, nameSyntaxOnly, declaredPackage},
	"scheme":     {"", "list", true, "letrec", specialized, nameSyntaxOnly, declaredPackage},
	"solidity":   {"function_definition constructor_definition", "call_expression emit_statement", false, "library_call", specialized, nameSyntaxOnly, pathModule},
	"swift":      {"function_declaration lambda_literal", "call_expression", true, "argument_label", specialized, nameSyntaxOnly, declaredPackage},
	"tsx":        web,
	"typescript": web,
	"vue":        {functions: web.functions, calls: web.calls, construct: "script", scope: specialized, names: web.names},
	"xml":        {construct: "namespace", scope: structural, names: nameXML},
	"yaml":       {construct: "anchor", scope: structural, names: nameSyntaxOnly},
}
var web = descriptor{functions: "function_declaration method_definition arrow_function function_expression generator_function_declaration", calls: "call_expression new_expression", construct: "named_import", scope: lexical, names: nameJS}

// unboundImport is what a language writes to import names that the graph does not
// bind. Calls through them stay in unresolved_calls.
type unboundImport struct {
	forms []string
	// nodes are the statements that import. Where an import is a call instead,
	// calls is its node and heads what it calls.
	nodes        string
	calls, heads string
}

var unboundImports = map[string]unboundImport{
	"bash":       {forms: []string{"wildcard"}, calls: "command", heads: "source ."},
	"c_sharp":    {forms: []string{"module", "wildcard"}, nodes: "using_directive"},
	"circom":     {forms: []string{"wildcard"}, nodes: "include_directive"},
	"clojure":    {forms: []string{"wildcard"}, calls: "list_lit", heads: "ns"},
	"commonlisp": {forms: []string{"wildcard"}, calls: "list_lit", heads: "defpackage in-package"},
	"cpp":        {forms: []string{"module", "wildcard"}, nodes: "using_declaration namespace_alias_definition"},
	"dart":       {forms: []string{"wildcard"}, nodes: "import_or_export"},
	"elixir":     {forms: []string{"wildcard"}, calls: "call", heads: "import alias"},
	"go":         {forms: []string{"wildcard"}},
	"groovy":     {forms: []string{"module", "wildcard"}, nodes: "groovy_import"},
	"hack":       {forms: []string{"module"}, nodes: "namespace_use_declaration"},
	"java":       {forms: []string{"module", "wildcard"}, nodes: "import_declaration"},
	"jsonnet":    {forms: []string{"module"}},
	"julia":      {forms: []string{"module", "wildcard"}, nodes: "using_statement import_statement", calls: "call_expression", heads: "include"},
	"kotlin":     {forms: []string{"module", "wildcard"}, nodes: "import_header"},
	"lua":        {forms: []string{"module"}},
	"move":       {forms: []string{"module"}, nodes: "use_declaration"},
	"ocaml":      {forms: []string{"module", "wildcard"}, nodes: "open_module"},
	"perl":       {forms: []string{"module"}, nodes: "use_statement"},
	"php":        {forms: []string{"module"}, nodes: "namespace_use_declaration"},
	"powershell": {forms: []string{"wildcard"}, calls: "command", heads: "."},
	"python":     {forms: []string{"wildcard"}},
	"ql":         {forms: []string{"module", "wildcard"}, nodes: "importDirective import"},
	"r":          {forms: []string{"wildcard"}, calls: "call", heads: "source"},
	"ruby":       {forms: []string{"module", "wildcard"}, calls: "call", heads: "require require_relative include"},
	"rust":       {forms: []string{"wildcard"}},
	"scala":      {forms: []string{"module", "wildcard"}, nodes: "import_declaration"},
	"scheme":     {forms: []string{"module", "wildcard"}, calls: "list", heads: "import"},
	"solidity":   {forms: []string{"module", "wildcard"}, nodes: "import_directive"},
	"swift":      {forms: []string{"module", "wildcard"}, nodes: "import_declaration"},
}

// ImportReason is the registry reason for imports in a grammar whose
// listed import forms bind no names.
func ImportReason(forms []string) string {
	return "unbound import forms: " + strings.Join(forms, " ")
}

// packagedLanguages are those whose package manifests the graph reads.
const packagedLanguages = "go javascript typescript vue rust cairo"

// Every observable capability and coverage fallback comes from this registry.
func capability(lang, rel string) (string, string, string) {
	construct, status, reason := enumerated(lang, rel)
	if forms := unboundImports[lang].forms; rel == "imports" && status != relation.SupportInapplicable && len(forms) > 0 {
		return construct, relation.SupportPartial, ImportReason(forms)
	}
	return construct, status, reason
}

// enumerated is a relation's support from the grammar's construct
// enumeration alone, before unbound import forms are counted.
func enumerated(lang, rel string) (string, string, string) {
	d := providers[lang]
	if rel == "nodes" {
		return "syntax", relation.SupportSupported, ""
	}
	if d.definesLabels() && rel == "definitions" {
		return d.construct, relation.SupportSupported, ""
	}
	if d.construct == "imported_message" && rel == "imports" {
		return d.construct, relation.SupportSupported, ""
	}
	if d.definesLabels() && rel == "imports" {
		return d.construct, relation.SupportInapplicable, "no imports"
	}
	if has("packages exports", rel) {
		switch {
		case has(packagedLanguages, lang):
			return "package_manifest", relation.SupportSupported, ""
		case d.scope == structural:
			return "package_manifest", relation.SupportInapplicable, "no packages of its own"
		}
		return "package_manifest", relation.SupportPartial, "package manifests are not read"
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

// scoped reports whether recordScope has something to say.
func (a *analysis) scoped(lang string, direct, directImports bool) bool {
	return slices.ContainsFunc(semantic, func(rel string) bool {
		return (!directImports || rel != "imports") && a.partlyRead(lang, rel, direct)
	})
}

func (a *analysis) partlyRead(lang, rel string, direct bool) bool {
	if direct && has("definitions calls imports unresolved_calls call_candidates", rel) {
		return false
	}
	_, status, _ := enumerated(lang, rel)
	return status == relation.SupportPartial && a.request[rel]
}

// GitCapabilityView optionally reports whether a root resides in a Git
// repository so capabilities can mark Git relations inapplicable on non-repo
// roots without doing Git work when capabilities is not queried.
type GitCapabilityView interface {
	HasGitRepository(ctx context.Context) bool
}

var gitRelationNames = []string{"git_commits", "git_commit_files", "git_refs", "git_status"}

func gitCapabilities(r rows, hasRepo bool) {
	status, reason := "supported", ""
	if !hasRepo {
		status, reason = "inapplicable", "not a git repository"
	}
	for _, rel := range gitRelationNames {
		r.add("capabilities", "git", rel, "repository", status, nullable(reason))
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
	if rel == "packages" {
		return
	}
	// A call through an unbound import form is recorded in
	// unresolved_calls, so those forms need no file-wide gap.
	if a.partlyRead(file.Lang, rel, direct) {
		a.gap(file, rel, "partial_provider", "resolution", int64(root.Line), int64(root.Column), id)
	}
}
