package forbiddencalls

import (
	"go/ast"
	"go/token"
	"go/types"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var requestMetadataAndCatalog = []invariants.Invariant{{
	// Compaction clears per-request projection and notice state through
	// State.ClearProjection so producer-assigned RequestAssembly.Role survives.
	Name: "compaction-clears-projection-via-state-method",
	Anchors: []invariants.Anchor{
		invariants.Decl("pkg/requestframe", "State"),
		invariants.Func("pkg/requestframe", "State.ClearProjection"),
	},
	Check: func(r *invariants.Run) {
		const pkgPath = "github.com/lycaon/lycaon/pkg/requestframe"
		pkgs := r.TypedPackages("internal/llm/compaction", "internal/session/history")
		r.Expect(len(pkgs), "compaction and history packages")
		for _, pkg := range pkgs {
			for _, f := range pkg.Files {
				ast.Inspect(f.Syntax(), func(n ast.Node) bool {
					assign, ok := n.(*ast.AssignStmt)
					if !ok || assign.Tok != token.ASSIGN || len(assign.Lhs) != len(assign.Rhs) {
						return true
					}
					for i, lhs := range assign.Lhs {
						sel, ok := lhs.(*ast.SelectorExpr)
						if !ok || sel.Sel.Name != "RequestAssembly" {
							continue
						}
						if isZeroRequestFrameState(pkg.TypesInfo, assign.Rhs[i], pkgPath) {
							r.ReportAt(assign.Pos(), "RequestAssembly overwritten with zero requestframe.State; call RequestAssembly.ClearProjection() to preserve Role")
						}
					}
					return true
				})
			}
		}
	},
}, {
	// Pending-reference checks go through ContinuationSource.IsPendingReference
	// so explicit SummaryEvicted provenance is never bypassed by raw string comparisons.
	Name: "pending-reference-checks-use-continuation-source-method",
	Anchors: []invariants.Anchor{
		invariants.Decl("internal/messageview", "ContinuationSourceReference"),
		invariants.Func("internal/messageview", "ContinuationSource.IsPendingReference"),
	},
	Exempt: []invariants.Exemption{
		{Key: "internal/llm/compaction/continuation_enrichment.go", Reason: "checks whether any source in the synthesis pass was summarized regardless of eviction"},
		{Key: "internal/llm/compaction/summary_pages.go", Reason: "summarizedThrough tracks the highest non-reference ordinal across sources"},
	},
	Check: func(r *invariants.Run) {
		const pkgPath = "github.com/lycaon/lycaon/internal/messageview"
		pkgs := r.TypedPackages("internal/llm/compaction", "internal/session/history")
		r.Expect(len(pkgs), "compaction and history packages")
		for _, pkg := range pkgs {
			for _, f := range pkg.Files {
				ast.Inspect(f.Syntax(), func(n ast.Node) bool {
					bin, ok := n.(*ast.BinaryExpr)
					if !ok || (bin.Op != token.EQL && bin.Op != token.NEQ) {
						return true
					}
					if isConstRef(pkg.TypesInfo, bin.X, pkgPath, "ContinuationSourceReference") ||
						isConstRef(pkg.TypesInfo, bin.Y, pkgPath, "ContinuationSourceReference") {
						if !r.Exempt(f.Rel) {
							r.ReportAt(bin.Pos(), "direct comparison against ContinuationSourceReference; use ContinuationSource.IsPendingReference()")
						}
					}
					return true
				})
			}
		}
	},
}, {
	// Process-wide catalog snapshots publish through providerprofile so model
	// namespaces, thinking rules, cutoffs, and prompt-cache rules stay coherent.
	Name: "catalog-snapshots-publish-through-providerprofile",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/llm/providerprofile", "PublishCatalogSnapshot"),
		invariants.Func("internal/llm/modelinfo", "StoreCatalogSnapshot"),
	},
	Exempt: []invariants.Exemption{
		{Key: "internal/llm/providerprofile/catalog_rules.go", Reason: "the single production publication owner"},
		{Key: "internal/llm/modelinfo/model_match_test.go", Reason: "package-internal unit tests for modelinfo snapshot storage"},
		{Key: "internal/llm/provider_config_small_test.go", Reason: "unit test directly exercising modelinfo empty-namespace clearing"},
		{Key: "internal/llm/discovery/ollama_thinking_test.go", Reason: "unit test exercising modelinfo thinking snapshot without providerprofile"},
	},
	Check: func(r *invariants.Run) {
		const modelinfoPkg = "github.com/lycaon/lycaon/internal/llm/modelinfo"
		files := r.GoFiles(invariants.AnyGo, testDirs...)
		r.Expect(len(files), "Go files")
		for _, f := range files {
			if f.Rel == "internal/llm/modelinfo/model_match.go" {
				continue
			}
			f.Selectors(f.Syntax(), func(sel *ast.SelectorExpr, pkg, name string) {
				if pkg == modelinfoPkg && name == "StoreCatalogSnapshot" && !r.Exempt(f.Rel) {
					r.ReportAt(sel.Pos(), "direct modelinfo.StoreCatalogSnapshot call; publish through providerprofile.PublishCatalogRules or PublishCatalogSnapshot")
				}
			})
			if strings.HasPrefix(f.Rel, "internal/llm/modelinfo/") {
				ast.Inspect(f.Syntax(), func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "StoreCatalogSnapshot" && !r.Exempt(f.Rel) {
						r.ReportAt(call.Pos(), "direct StoreCatalogSnapshot call; publish through providerprofile.PublishCatalogRules or PublishCatalogSnapshot")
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

func isZeroRequestFrameState(info *types.Info, expr ast.Expr, pkgPath string) bool {
	expr = ast.Unparen(expr)
	if unary, ok := expr.(*ast.UnaryExpr); ok && unary.Op == token.AND {
		expr = ast.Unparen(unary.X)
	}
	lit, ok := expr.(*ast.CompositeLit)
	if !ok || len(lit.Elts) != 0 {
		return false
	}
	t := info.TypeOf(lit)
	if ptr, ok := t.(*types.Pointer); ok {
		t = ptr.Elem()
	}
	named, ok := t.(*types.Named)
	return ok && named.Obj() != nil && named.Obj().Pkg() != nil &&
		named.Obj().Pkg().Path() == pkgPath && named.Obj().Name() == "State"
}

func isConstRef(info *types.Info, expr ast.Expr, pkgPath, name string) bool {
	sel, ok := ast.Unparen(expr).(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return false
	}
	obj := info.Uses[sel.Sel]
	return obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == pkgPath
}
