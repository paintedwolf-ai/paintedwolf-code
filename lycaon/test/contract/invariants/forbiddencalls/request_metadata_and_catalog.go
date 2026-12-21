package forbiddencalls

import (
	"go/ast"
	"go/types"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const (
	modelinfoPkgPath       = "github.com/lycaon/lycaon/internal/llm/modelinfo"
	providerprofilePkgPath = "github.com/lycaon/lycaon/internal/llm/providerprofile"
)

var requestMetadataAndCatalog = []invariants.Invariant{{
	// Production process-wide catalog snapshots publish solely through
	// providerprofile.PublishCatalogSnapshot so model namespaces, thinking rules,
	// cutoffs, and prompt-cache rules stay coherent across every package
	// including internal/llm/modelinfo itself.
	Name: "catalog-snapshots-publish-through-providerprofile",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/llm/providerprofile", "PublishCatalogSnapshot"),
		invariants.Func("internal/llm/modelinfo", "StoreCatalogSnapshot"),
	},
	Check: func(r *invariants.Run) {
		pkgs := r.TypedPackages(invariants.Source...)
		r.Expect(len(pkgs), "production packages")
		foundOwner := false
		for _, pkg := range pkgs {
			for _, f := range pkg.Files {
				var currentFunc string
				var stack []ast.Node
				ast.Inspect(f.Syntax(), func(n ast.Node) bool {
					if n == nil {
						if len(stack) > 0 {
							popped := stack[len(stack)-1]
							stack = stack[:len(stack)-1]
							if _, ok := popped.(*ast.FuncDecl); ok {
								currentFunc = ""
							}
						}
						return false
					}
					stack = append(stack, n)
					if fn, ok := n.(*ast.FuncDecl); ok && fn.Recv == nil {
						currentFunc = fn.Name.Name
					}
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					if !isTypedFuncCall(pkg.Info, call.Fun, modelinfoPkgPath, "StoreCatalogSnapshot") {
						return true
					}
					if pkg.Path == providerprofilePkgPath && currentFunc == "PublishCatalogSnapshot" {
						foundOwner = true
						return true
					}
					r.ReportAt(call.Pos(), "direct modelinfo.StoreCatalogSnapshot call in production (%s); publish through providerprofile.PublishCatalogSnapshot", f.Rel)
					return true
				})
			}
		}
		if !foundOwner {
			r.Report("providerprofile.PublishCatalogSnapshot did not call modelinfo.StoreCatalogSnapshot")
		}
	},
}, {
	// Tests that mutate process-wide catalog rules must route through the shared
	// providerprofiletest helper so the captured prior snapshot is always restored.
	Name: "tests-publish-catalog-through-scoped-helper",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/llm/providerprofile/providerprofiletest", "Publish"),
		invariants.Func("internal/llm/providerprofile/providerprofiletest", "RestoreOnCleanup"),
		invariants.Func("internal/llm/providerprofile", "PublishCatalogRules"),
		invariants.Func("internal/llm/providerprofile", "PublishCatalogSnapshot"),
		invariants.Func("internal/llm/modelinfo", "StoreCatalogSnapshot"),
	},
	Exempt: []invariants.Exemption{
		{Key: "internal/llm/discovery/ollama_thinking_test.go", Reason: "providerprofile imports discovery (import cycle with providerprofiletest); captures and restores exact prior modelinfo snapshot"},
		{Key: "internal/llm/modelinfo/model_match_test.go", Reason: "package-internal unit test for modelinfo.StoreCatalogSnapshot (cannot import providerprofiletest); captures and restores exact prior snapshot"},
		{Key: "internal/llm/providerprofile/prompt_cache_test.go", Reason: "package-internal unit test for providerprofile.PublishCatalogRules (cannot import providerprofiletest); captures and restores exact prior snapshot"},
	},
	Check: func(r *invariants.Run) {
		files := r.GoFiles(invariants.Tests, testDirs...)
		r.Expect(len(files), "Go test files")
		for _, f := range files {
			if strings.HasPrefix(f.Rel, "internal/llm/providerprofile/providerprofiletest/") {
				continue
			}
			f.Selectors(f.Syntax(), func(sel *ast.SelectorExpr, pkg, name string) {
				isCatalogMutation := (pkg == providerprofilePkgPath && (name == "PublishCatalogRules" || name == "PublishCatalogSnapshot")) ||
					(pkg == modelinfoPkgPath && name == "StoreCatalogSnapshot")
				if isCatalogMutation && !r.Exempt(f.Rel) {
					r.ReportAt(sel.Pos(), "direct %s.%s in test; use providerprofiletest.Publish or providerprofiletest.RestoreOnCleanup", pkg, name)
				}
			})
			inProviderProfile := strings.HasPrefix(f.Rel, "internal/llm/providerprofile/")
			inModelInfo := strings.HasPrefix(f.Rel, "internal/llm/modelinfo/")
			if inProviderProfile || inModelInfo {
				ast.Inspect(f.Syntax(), func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					ident, ok := ast.Unparen(call.Fun).(*ast.Ident)
					if !ok {
						return true
					}
					isLocalMutation := (inProviderProfile && (ident.Name == "PublishCatalogRules" || ident.Name == "PublishCatalogSnapshot")) ||
						(inModelInfo && ident.Name == "StoreCatalogSnapshot")
					if isLocalMutation && !r.Exempt(f.Rel) {
						r.ReportAt(call.Pos(), "direct %s in package-internal test; capture and restore prior snapshot or add a narrow exemption", ident.Name)
					}
					return true
				})
			}
		}
	},
}}

func isTypedFuncCall(info *types.Info, fun ast.Expr, pkgPath, name string) bool {
	var ident *ast.Ident
	switch fn := ast.Unparen(fun).(type) {
	case *ast.Ident:
		ident = fn
	case *ast.SelectorExpr:
		ident = fn.Sel
	default:
		return false
	}
	obj, ok := info.Uses[ident].(*types.Func)
	return ok && obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == pkgPath && obj.Name() == name
}
