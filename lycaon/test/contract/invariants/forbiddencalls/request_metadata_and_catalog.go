package forbiddencalls

import (
	"go/ast"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var requestMetadataAndCatalog = []invariants.Invariant{{
	// Production process-wide catalog snapshots publish through providerprofile
	// so model namespaces, thinking rules, cutoffs, and prompt-cache rules stay coherent.
	Name: "catalog-snapshots-publish-through-providerprofile",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/llm/providerprofile", "PublishCatalogSnapshot"),
		invariants.Func("internal/llm/modelinfo", "StoreCatalogSnapshot"),
	},
	Exempt: []invariants.Exemption{
		{Key: "internal/llm/providerprofile/catalog_rules.go", Reason: "the single production catalog publication owner"},
	},
	Check: func(r *invariants.Run) {
		const modelinfoPkg = "github.com/lycaon/lycaon/internal/llm/modelinfo"
		files := r.GoFiles(invariants.Production, testDirs...)
		r.Expect(len(files), "production Go files")
		for _, f := range files {
			if f.Rel == "internal/llm/modelinfo/model_match.go" {
				continue
			}
			f.Selectors(f.Syntax(), func(sel *ast.SelectorExpr, pkg, name string) {
				if pkg == modelinfoPkg && name == "StoreCatalogSnapshot" && !r.Exempt(f.Rel) {
					r.ReportAt(sel.Pos(), "direct modelinfo.StoreCatalogSnapshot call in production; publish through providerprofile.PublishCatalogRules or PublishCatalogSnapshot")
				}
			})
			if strings.HasPrefix(f.Rel, "internal/llm/modelinfo/") {
				ast.Inspect(f.Syntax(), func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "StoreCatalogSnapshot" && !r.Exempt(f.Rel) {
						r.ReportAt(call.Pos(), "direct StoreCatalogSnapshot call in production; publish through providerprofile.PublishCatalogRules or PublishCatalogSnapshot")
					}
					return true
				})
			}
		}
	},
}, {
	// Tests that publish process-wide catalog rules must restore the captured
	// snapshot rather than wiping all four rule domains with nil.
	Name: "tests-restore-captured-catalog-snapshot",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/llm/providerprofile", "PublishCatalogRules"),
		invariants.Func("internal/llm/providerprofile", "PublishCatalogSnapshot"),
	},
	Check: func(r *invariants.Run) {
		files := r.GoFiles(invariants.Tests, testDirs...)
		r.Expect(len(files), "Go test files")
		for _, f := range files {
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) != 4 {
					return true
				}
				name := ""
				switch fn := call.Fun.(type) {
				case *ast.Ident:
					name = fn.Name
				case *ast.SelectorExpr:
					name = fn.Sel.Name
				}
				if name != "PublishCatalogRules" {
					return true
				}
				allNil := true
				for _, arg := range call.Args {
					if id, ok := ast.Unparen(arg).(*ast.Ident); !ok || id.Name != "nil" {
						allNil = false
						break
					}
				}
				if allNil {
					r.ReportAt(call.Pos(), "PublishCatalogRules(nil, nil, nil, nil) wipes global catalog state; capture ActiveCatalogRules() and restore with PublishCatalogSnapshot(prev)")
				}
				return true
			})
		}
	},
}}
