package forbiddencalls

import (
	"github.com/lycaon/lycaon/test/contract/invariants"
	"go/ast"
)

// Catalog connections are charged on driver connect/close. Returning a DB
// pool from an uncharged open silently bypasses physical connection ownership.
var descriptorAdmission = []invariants.Invariant{{
	Name:    "catalog-sqlite-opens-use-admission",
	Anchors: []invariants.Anchor{invariants.Func("internal/db", "OpenCatalog")},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal/sourcecatalog") {
			f.Selectors(f.Syntax(), func(sel *ast.SelectorExpr, pkg, name string) {
				if (pkg == "database/sql" && (name == "Open" || name == "OpenDB")) || (pkg == "modernc.org/sqlite" && name == "NewConnector") {
					r.ReportAt(sel.Pos(), "catalog SQLite requires db.OpenCatalog for physical handle admission")
				}
			})
		}
	},
}}
