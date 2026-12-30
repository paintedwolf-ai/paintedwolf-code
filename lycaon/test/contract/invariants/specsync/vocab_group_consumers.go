package specsync

import (
	"go/ast"
	"go/token"
	"go/types"
	"path"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/odvcencio/gotreesitter"
	"github.com/paintedwolf-ai/snib"
)

func verifyGroupedVocabGoConsumers(r *invariants.Run, wantGoFuncs map[string]map[string]bool, groups goVocabGroups) {
	r.Expect(len(groups), "typed Go vocabularies with declared groups")
	observed := map[string]int{}
	program := r.Types()
	var file *invariants.GoFile
	report := func(pos token.Pos, typ types.Type, matches []string) {
		r.ReportAt(pos, invariants.ID{Call: "check", Finding: "violation", Key: file.Site(pos)}, "%s membership matches %s. Select the predicate for this decision.", typ, strings.Join(matches, ", "))
	}
	var candidates int
	for _, path := range program.Order {
		p := program.Packages[path]
		if p == nil || p.Info == nil {
			continue
		}
		for i, f := range p.Files {
			if isGeneratedGoFile(f.Rel) {
				continue
			}
			file = f
			ast.PreorderStack(p.Syntax()[i], nil, func(n ast.Node, parents []ast.Node) bool {
				candidates += groups.checkNode(p.Info, n, parents, report)
				if node, ok := n.(*ast.Ident); ok {
					fn, ok := p.Info.Uses[node].(*types.Func)
					if ok && fn.Pkg() != nil {
						key := funcSymbolKey(fn)
						if wantGoFuncs[fn.Pkg().Path()][key] {
							observed[fn.Pkg().Path()+"."+key]++
						}
					}
				}
				return true
			})
		}
	}
	r.Expect(candidates, "production comparisons and tables on grouped Go vocabularies")
	r.Expect(len(observed), "non-generated production Go references to generated vocabulary group helpers")
}

// verifyGroupedVocabDenConsumers observes non-generated production Den calls to
// generated vocabulary group predicates in lycaon-den/src/, verifying required
// consumers whenever their declared groups exist in YAML.
func verifyGroupedVocabDenConsumers(r *invariants.Run, declared map[string]groupedVocabDecl, denPreds map[string]int) {
	observed := map[string]int{}
	for _, f := range r.Tree("lycaon-den/src", ".ts", ".tsx") {
		rel := "lycaon-den/src/" + f.Rel
		if isGeneratedOrTestDenFile(rel) {
			continue
		}
		text := f.Text()
		if !strings.Contains(text, "vocab-groups.generated") {
			continue
		}
		langName := "typescript"
		if path.Ext(rel) == ".tsx" {
			langName = "tsx"
		}
		src := f.Bytes()
		tree, lang, err := invariants.ParseTreeSitter(langName, src)
		must(r, "parse "+rel, err)
		collectDenVocabGroupUses(rel, tree.RootNode(), lang, src, denPreds, observed)
		tree.Release()
	}
	r.Expect(len(observed), "non-generated production Den callers of generated vocabulary group helpers")

	// Require non-generated production Den usage for core lifecycle groups
	// whenever those groups are declared in docs/openapi/vocab/*.yaml.
	required := []struct {
		vocab string
		group string
		pred  string
	}{
		{vocab: "DraftStatus", group: "discarded", pred: "isDraftStatusDiscarded"},
		{vocab: "WorkerStatus", group: "terminal", pred: "isWorkerStatusTerminal"},
		{vocab: "WorkerStatus", group: "in_progress", pred: "isWorkerStatusInProgress"},
	}
	for _, req := range required {
		doc, ok := declared[req.vocab]
		if !ok || !doc.inDenGroups() {
			continue
		}
		if _, hasGroup := doc.Groups[req.group]; !hasGroup {
			continue
		}
		if observed[req.pred] == 0 {
			r.ReportInput(snib.InputSite{File: denVocabGroupsPath, Line: max(denPreds[req.pred], 1), Key: req.pred}, invariants.ID{Call: "check", Finding: "violation", Key: req.pred}, "no non-generated production Den consumer calls %s (%s.%s)", req.pred, req.vocab, req.group)
		}
	}
}

func collectDenVocabGroupUses(rel string, root *gotreesitter.Node, lang *gotreesitter.Language, src []byte, denPreds map[string]int, observed map[string]int) {
	imported := map[string]string{}
	shadows := map[*gotreesitter.Node]map[string]bool{}
	var calls []*gotreesitter.Node
	var visit func(*gotreesitter.Node)
	visit = func(n *gotreesitter.Node) {
		switch n.Type(lang) {
		case "import_statement":
			source := n.ChildByFieldName("source", lang)
			if source != nil && importsGroupModule(rel, strings.Trim(source.Text(src), "'\"")) {
				collectImportSpecifiers(n, lang, src, denPreds, imported)
			}
			return
		case "call_expression":
			if fn := n.ChildByFieldName("function", lang); fn != nil && fn.Type(lang) == "identifier" {
				calls = append(calls, fn)
			}
		}
		if binding, scope := denBindingScope(n, lang); binding != nil && scope != nil {
			if shadows[scope] == nil {
				shadows[scope] = map[string]bool{}
			}
			collectBindingNames(binding, lang, src, shadows[scope])
		}
		for i := 0; i < n.NamedChildCount(); i++ {
			visit(n.NamedChild(i))
		}
	}
	visit(root)
	// A later declaration in the same block also shadows the import.
calls:
	for _, fn := range calls {
		name := fn.Text(src)
		exported, ok := imported[name]
		if !ok {
			continue
		}
		for scope := fn.Parent(); scope != nil; scope = scope.Parent() {
			if shadows[scope][name] {
				continue calls
			}
		}
		observed[exported]++
	}
}

func importsGroupModule(rel, specifier string) bool {
	if !strings.HasPrefix(specifier, "./") && !strings.HasPrefix(specifier, "../") {
		return false
	}
	target := path.Join(path.Dir(rel), specifier)
	stem := strings.TrimSuffix(denVocabGroupsPath, ".ts")
	return target == denVocabGroupsPath || target == stem || target == stem+".js"
}

// Bindings are local to the containing lexical scope, except var, which
// belongs to the surrounding function even inside a nested statement block.
func denBindingScope(n *gotreesitter.Node, lang *gotreesitter.Language) (*gotreesitter.Node, *gotreesitter.Node) {
	field := "name"
	functionScoped := false
	switch n.Type(lang) {
	case "arrow_function", "catch_clause":
		param := n.ChildByFieldName("parameter", lang)
		return param, n
	case "for_in_statement":
		kind := n.ChildByFieldName("kind", lang)
		if kind == nil {
			return nil, nil
		}
		if kind.Type(lang) != "var" {
			left := n.ChildByFieldName("left", lang)
			return left, n
		}
		field, functionScoped = "left", true
	case "function_expression", "generator_function", "class":
		name := n.ChildByFieldName("name", lang)
		return name, n
	case "required_parameter", "optional_parameter":
		return n.ChildByFieldName("pattern", lang), n.Parent().Parent()
	case "variable_declarator":
		functionScoped = n.Parent().Type(lang) == "variable_declaration"
	case "function_declaration", "generator_function_declaration", "class_declaration", "enum_declaration":
	default:
		return nil, nil
	}
	for scope := n.Parent(); scope != nil; scope = scope.Parent() {
		switch scope.Type(lang) {
		case "statement_block", "for_statement", "for_in_statement", "switch_body":
			if functionScoped {
				continue
			}
		case "program", "arrow_function", "function_expression", "function_declaration", "generator_function", "generator_function_declaration", "method_definition":
		default:
			continue
		}
		return n.ChildByFieldName(field, lang), scope
	}
	return nil, nil
}

func collectBindingNames(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte, names map[string]bool) {
	if n == nil {
		return
	}
	switch n.Type(lang) {
	case "identifier", "type_identifier", "shorthand_property_identifier_pattern":
		names[n.Text(src)] = true
	case "pair_pattern":
		collectBindingNames(n.ChildByFieldName("value", lang), lang, src, names)
	case "assignment_pattern", "object_assignment_pattern":
		collectBindingNames(n.ChildByFieldName("left", lang), lang, src, names)
	case "object_pattern", "array_pattern", "rest_pattern":
		for i := 0; i < n.NamedChildCount(); i++ {
			collectBindingNames(n.NamedChild(i), lang, src, names)
		}
	}
}

func collectImportSpecifiers(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte, denPreds map[string]int, imported map[string]string) {
	if node == nil {
		return
	}
	for i := 0; i < node.ChildCount(); i++ {
		if node.Child(i).Type(lang) == "type" {
			return
		}
	}
	if node.Type(lang) == "import_specifier" {
		nameNode := node.ChildByFieldName("name", lang)
		if nameNode != nil {
			exported := nameNode.Text(src)
			if denPreds[exported] > 0 {
				local := exported
				if alias := node.ChildByFieldName("alias", lang); alias != nil {
					local = alias.Text(src)
				}
				imported[local] = exported
			}
		}
		return
	}
	for i := 0; i < node.NamedChildCount(); i++ {
		collectImportSpecifiers(node.NamedChild(i), lang, src, denPreds, imported)
	}
}

func funcSymbolKey(fn *types.Func) string {
	sig, ok := fn.Type().(*types.Signature)
	if !ok {
		return fn.Name()
	}
	if recv := sig.Recv(); recv != nil {
		if named, ok := recv.Type().(*types.Named); ok {
			return named.Obj().Name() + "." + fn.Name()
		}
	}
	return fn.Name()
}

func isGeneratedGoFile(rel string) bool {
	return strings.HasSuffix(rel, ".generated.go") || strings.HasSuffix(rel, "_generated.go")
}

func isGeneratedOrTestDenFile(rel string) bool {
	if strings.HasPrefix(rel, "lycaon-den/src/test/") || strings.Contains(rel, "/__tests__/") || strings.Contains(rel, "/testdata/") {
		return true
	}
	base := path.Base(rel)
	if strings.Contains(base, ".generated.") || strings.Contains(base, ".test.") || strings.Contains(base, ".spec.") {
		return true
	}
	return rel == "lycaon-den/src/api/types.ts"
}
