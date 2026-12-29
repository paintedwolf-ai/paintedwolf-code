package forbiddencalls

import (
	"go/ast"
	"regexp"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// connectionChange finds a statement that changes a connection's transaction
// or its attached databases, anywhere in a script.
var connectionChange = regexp.MustCompile(`(?i)(?:^|;)\s*(?:ATTACH|DETACH|BEGIN|COMMIT|ROLLBACK|SAVEPOINT|RELEASE)\b`)

var databaseConnections = []invariants.Invariant{{
	// The driver answers that the context ended even if such a statement took
	// effect. sqlconn.Change runs it to its end, so the host knows which
	// transaction and which databases a connection has.
	Name:    "database-connection-changes-run-to-their-end",
	Claim:   "Statements that change a database connection's transaction or attached databases run through sqlconn.Change so they finish cleanly.",
	Anchors: []invariants.Anchor{invariants.Func("internal/howl/internal/sqlconn", "Change")},
	Check: func(r *invariants.Run) {
		var statements []invariants.Identity
		for _, recv := range []string{"DB", "Conn", "Tx"} {
			for _, name := range []string{"Exec", "ExecContext", "Query", "QueryContext", "QueryRow", "QueryRowContext", "Prepare", "PrepareContext"} {
				statements = append(statements, invariants.Identity{Pkg: "database/sql", Recv: recv, Name: name})
			}
		}
		for _, pkg := range r.TypedPackages("internal/howl") {
			syntax := pkg.Syntax()
			for i, f := range pkg.Files {
				if invariants.Under(f, "internal/howl/internal/sqlconn") {
					continue
				}
				r.RefsTo(f, syntax[i], func(ref invariants.Reference) {
					if ref.Use != invariants.RefCall {
						return
					}
					call := ref.Node.(*ast.CallExpr)
					for _, arg := range call.Args {
						// A name added to a statement does not change its kind.
						for {
							sum, ok := ast.Unparen(arg).(*ast.BinaryExpr)
							if !ok {
								break
							}
							if _, whole := constantString(pkg.Info, arg); whole {
								break
							}
							arg = sum.X
						}
						if text, ok := constantString(pkg.Info, arg); ok && connectionChange.MatchString(text) {
							r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(call.Pos())}, "%q changes the connection; run it through sqlconn.Change", text)
						}
					}
				}, statements...)
			}
		}
	},
}}
