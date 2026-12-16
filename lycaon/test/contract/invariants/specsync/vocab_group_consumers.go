package specsync

import (
	"go/ast"
	"go/types"
	"path"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/odvcencio/gotreesitter"
)

// verifyGroupedVocabGoConsumers observes non-generated production Go calls to
// generated vocabulary group helpers across internal/ and cmd/, keeping
// consumer coverage distinct from export parity.
func verifyGroupedVocabGoConsumers(r *invariants.Run, wantGoFuncs map[string]map[string]bool) {
	observed := map[string]int{}
	for _, p := range r.TypedPackages("internal", "cmd") {
		for _, f := range p.Files {
			if isGeneratedGoFile(f.Rel) {
				continue
			}
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				id, ok := n.(*ast.Ident)
				if !ok {
					return true
				}
				fn, ok := p.Info.Uses[id].(*types.Func)
				if !ok || fn.Pkg() == nil {
					return true
				}
				pkgFuncs := wantGoFuncs[fn.Pkg().Path()]
				if pkgFuncs == nil {
					return true
				}
				key := funcSymbolKey(fn)
				if pkgFuncs[key] {
					observed[fn.Pkg().Path()+"."+key]++
				}
				return true
			})
		}
	}
	r.Expect(len(observed), "non-generated production Go callers of generated vocabulary group helpers")
}

// verifyGroupedVocabDenConsumers observes non-generated production Den calls to
// generated vocabulary group predicates in lycaon-den/src/, verifying required
// consumers whenever their declared groups exist in YAML.
func verifyGroupedVocabDenConsumers(r *invariants.Run, declared map[string]groupedVocabDecl, denPreds map[string]bool) {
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
		collectDenVocabGroupUses(tree.RootNode(), lang, src, denPreds, observed)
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
			r.Report("no non-generated production Den consumer calls %s (%s.%s)", req.pred, req.vocab, req.group)
		}
	}
}

func collectDenVocabGroupUses(root *gotreesitter.Node, lang *gotreesitter.Language, src []byte, denPreds map[string]bool, observed map[string]int) {
	imported := map[string]string{} // local identifier -> exported predicate name
	var walkImports func(*gotreesitter.Node)
	walkImports = func(n *gotreesitter.Node) {
		if n == nil {
			return
		}
		if n.Type(lang) == "import_statement" {
			source := n.ChildByFieldName("source", lang)
			if source != nil && strings.Contains(source.Text(src), "vocab-groups.generated") {
				collectImportSpecifiers(n, lang, src, denPreds, imported)
			}
			return
		}
		for i := 0; i < n.NamedChildCount(); i++ {
			walkImports(n.NamedChild(i))
		}
	}
	walkImports(root)
	if len(imported) == 0 {
		return
	}

	var walkUses func(*gotreesitter.Node)
	walkUses = func(n *gotreesitter.Node) {
		if n == nil || n.Type(lang) == "import_statement" {
			return
		}
		if n.Type(lang) == "identifier" {
			if exported, ok := imported[n.Text(src)]; ok {
				observed[exported]++
			}
		}
		for i := 0; i < n.NamedChildCount(); i++ {
			walkUses(n.NamedChild(i))
		}
	}
	walkUses(root)
}

func collectImportSpecifiers(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte, denPreds map[string]bool, imported map[string]string) {
	if node == nil {
		return
	}
	if node.Type(lang) == "import_specifier" {
		nameNode := node.ChildByFieldName("name", lang)
		if nameNode != nil {
			exported := nameNode.Text(src)
			if denPreds[exported] {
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
