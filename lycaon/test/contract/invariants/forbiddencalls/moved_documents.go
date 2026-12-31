package forbiddencalls

import (
	"go/ast"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// placeSteps write where a file or folder is, through placeQueries, which only
// the file that declares the steps may use.
var (
	placeSteps   = []string{"upsertSourceHead", "transitionDirectoryWithCache"}
	placeQueries = []string{"UpsertSourceHeadEntry", "TransitionSourceDirectory"}
)

var movedDocuments = []invariants.Invariant{{
	Name:  "recorded-moves-take-documents-along",
	Claim: "An open document belongs to a file; whoever records the file at another place takes the document along in the same transaction.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/sourceledger", "movedDocuments.follow"),
		invariants.Func("internal/sourceledger", "upsertSourceHead"),
		invariants.Func("internal/sourceledger", "transitionDirectoryWithCache"),
	},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/sourceledger/store.go:trackFileTx", Reason: "records a file at the path where it was found, or a new file"},
	},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal") {
			if strings.HasPrefix(f.Rel, "internal/db/") {
				continue
			}
			f.Funcs(func(fn *ast.FuncDecl) {
				var writes []*ast.CallExpr
				follows := false
				invariants.CallExprs(fn.Body, func(call *ast.CallExpr) {
					name := calledName(call)
					follows = follows || name == "follow"
					if slices.Contains(placeSteps, name) || slices.Contains(placeQueries, name) && f.Rel != "internal/sourceledger/namespace.go" {
						writes = append(writes, call)
					}
				})
				for _, call := range writes {
					id := invariants.ID{Call: "check", Finding: "violation", Key: f.Rel + ":" + fn.Name.Name}
					if !follows && !r.Exempt(id) {
						r.ReportAt(call.Pos(), id, "%s records a file's place without its open documents; call movedDocuments.follow in the same transaction", fn.Name.Name)
					}
				}
			})
		}
	},
}}

func calledName(call *ast.CallExpr) string {
	switch fun := call.Fun.(type) {
	case *ast.Ident:
		return fun.Name
	case *ast.SelectorExpr:
		return fun.Sel.Name
	}
	return ""
}
