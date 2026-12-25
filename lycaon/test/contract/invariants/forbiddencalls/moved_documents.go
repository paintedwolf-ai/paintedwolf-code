package forbiddencalls

import (
	"go/ast"
	"go/token"
	"go/types"
	"regexp"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"golang.org/x/tools/go/types/typeutil"
)

// placeSteps write where a file or folder is, through placeQueries, which only
// the file that declares the steps may use.
var (
	placeSteps   = []string{"upsertSourceHead", "transitionDirectoryWithCache"}
	placeQueries = []string{"UpsertSourceHeadEntry", "TransitionSourceDirectory"}

	writesPlaceTable = regexp.MustCompile(`(?i)(INTO|UPDATE)\s+(source_head_entries|source_directories)\b`)
)

var movedDocuments = []invariants.Invariant{{
	// An open document belongs to a file. Whoever records the file at another
	// place takes the document along in the same transaction.
	Name: "recorded-moves-take-documents-along",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/sourceledger", "movedDocuments.follow"),
		invariants.Func("internal/sourceledger", "upsertSourceHead"),
		invariants.Func("internal/sourceledger", "transitionDirectoryWithCache"),
	},
	Exempt: []invariants.Exemption{
		{Key: "internal/sourceledger/store.go:trackFileTx", Reason: "records a file at the path where it was found, or a new file"},
		{Key: "internal/sourceledger/prepared.go:flushBufferedInserts", Reason: "writes the heads of new files, which no document belongs to yet"},
	},
	Check: func(r *invariants.Run) {
		for _, pkg := range r.TypedPackages("internal") {
			for i, syntax := range pkg.Syntax() {
				rel := pkg.Files[i].Rel
				if strings.HasPrefix(rel, "internal/db/") || strings.HasSuffix(rel, "_test.go") {
					continue
				}
				for _, decl := range syntax.Decls {
					fn, ok := decl.(*ast.FuncDecl)
					if !ok || fn.Body == nil {
						continue
					}
					writes, follows := placeWrites(pkg, rel, fn.Body)
					for _, pos := range writes {
						if !follows && !r.Exempt(rel+":"+fn.Name.Name) {
							r.ReportAt(pos, "%s records a file's place without its open documents; call movedDocuments.follow in the same transaction", fn.Name.Name)
						}
					}
				}
			}
		}
	},
}}

// placeWrites finds what a function writes to the recorded places, by query or
// by its own SQL, and whether it hands moves to movedDocuments.
func placeWrites(pkg *invariants.TypedPackage, rel string, body *ast.BlockStmt) (writes []token.Pos, follows bool) {
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.BasicLit:
			if n.Kind == token.STRING && writesPlaceTable.MatchString(n.Value) {
				writes = append(writes, n.Pos())
			}
		case *ast.CallExpr:
			callee, _ := typeutil.Callee(pkg.Info, n).(*types.Func)
			if callee == nil {
				return true
			}
			follows = follows || callee.Name() == "follow" && receiverName(callee) == "movedDocuments"
			if slices.Contains(placeSteps, callee.Name()) || slices.Contains(placeQueries, callee.Name()) && rel != "internal/sourceledger/namespace.go" {
				writes = append(writes, n.Pos())
			}
		}
		return true
	})
	return writes, follows
}

func receiverName(fn *types.Func) string {
	recv := fn.Signature().Recv()
	if recv == nil {
		return ""
	}
	of := recv.Type()
	if pointer, ok := of.(*types.Pointer); ok {
		of = pointer.Elem()
	}
	if named, ok := of.(*types.Named); ok {
		return named.Obj().Name()
	}
	return ""
}
