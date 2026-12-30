package forbiddencalls

import (
	"go/ast"
	"go/token"
	"go/types"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const (
	reviewToolsPkg         = "github.com/lycaon/lycaon/internal/tools"
	reviewCoverageTestFile = "internal/toolhost/refused_file_changes_test.go"
	reviewCoverageMapName  = "noChangesNothingReviewCallers"
)

var reviewFileChangesCoverage = []invariants.Invariant{{
	// Every production caller of (tools.ToolContext).ReviewFileChanges must be
	// registered in the unified refusal table so no file-change producer can
	// mutate disk, draft, or Git index when a rule or person refuses.
	Name:  "review-file-changes-callers-covered-by-refusal-table",
	Claim: "Every production caller of tools.ToolContext.ReviewFileChanges is registered in the unified refusal test table.",
	Anchors: []invariants.Anchor{
		invariants.Decl("internal/tools", "ToolContext"),
		invariants.File("lycaon/" + reviewCoverageTestFile),
	},
	Check: func(r *invariants.Run) {
		covered := loadCoveredReviewCallers(r)
		if len(covered) == 0 {
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "expected non-empty %s table in %s", reviewCoverageMapName, reviewCoverageTestFile)
			return
		}
		seen := make(map[string]bool, len(covered))
		for _, pkg := range r.TypedPackages(invariants.Source...) {
			syntax := pkg.Syntax()
			for i, f := range pkg.Files {
				ast.Inspect(syntax[i], func(n ast.Node) bool {
					ident, ok := n.(*ast.Ident)
					if !ok {
						return true
					}
					fn, ok := pkg.Info.Uses[ident].(*types.Func)
					if !ok || !isToolContextReviewFileChanges(fn) {
						return true
					}
					site := f.Site(ident.Pos())
					seen[site] = true
					if !covered[site] {
						r.ReportAt(ident.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: site}, "ReviewFileChanges caller %s is missing from %s in %s", site, reviewCoverageMapName, reviewCoverageTestFile)
					}
					return true
				})
			}
		}
		if len(seen) == 0 {
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "expected at least one production caller of tools.ToolContext.ReviewFileChanges")
			return
		}
		for site := range covered {
			if !seen[site] {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "stale entry %s in %s (%s) does not call tools.ToolContext.ReviewFileChanges", site, reviewCoverageMapName, reviewCoverageTestFile)
			}
		}
	},
}}

func isToolContextReviewFileChanges(fn *types.Func) bool {
	if fn == nil || fn.Pkg() == nil || fn.Pkg().Path() != reviewToolsPkg || fn.Name() != "ReviewFileChanges" {
		return false
	}
	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig.Recv() == nil {
		return false
	}
	recvType := sig.Recv().Type()
	if ptr, ok := recvType.(*types.Pointer); ok {
		recvType = ptr.Elem()
	}
	named, ok := recvType.(*types.Named)
	return ok && named.Obj() != nil && named.Obj().Name() == "ToolContext"
}

func loadCoveredReviewCallers(r *invariants.Run) map[string]bool {
	out := map[string]bool{}
	for _, f := range r.GoFiles(invariants.Tests, "internal/toolhost") {
		if !strings.HasSuffix(f.Rel, reviewCoverageTestFile) {
			continue
		}
		for _, decl := range f.Syntax().Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.VAR {
				continue
			}
			for _, spec := range gen.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok || len(vs.Names) != 1 || vs.Names[0].Name != reviewCoverageMapName || len(vs.Values) != 1 {
					continue
				}
				lit, ok := vs.Values[0].(*ast.CompositeLit)
				if !ok {
					continue
				}
				for _, elt := range lit.Elts {
					kv, ok := elt.(*ast.KeyValueExpr)
					if !ok {
						continue
					}
					bl, ok := kv.Key.(*ast.BasicLit)
					if !ok || bl.Kind != token.STRING {
						continue
					}
					if key, err := strconv.Unquote(bl.Value); err == nil && key != "" {
						out[key] = true
					}
				}
			}
		}
	}
	return out
}
