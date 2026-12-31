package forbiddencalls

import (
	"go/ast"
	"regexp"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// connectionChange finds a statement that changes a connection's transaction
// or its attached databases, anywhere in a script.
var connectionChange = regexp.MustCompile(`(?i)(?:^|;)\s*(?:ATTACH|DETACH|BEGIN|COMMIT|ROLLBACK|SAVEPOINT|RELEASE)\b`)

// stripSQLCommentsAndStrings removes SQLite line comments, block comments, and
// single-quoted string literals so bound or quoted text is not misread as a statement.
func stripSQLCommentsAndStrings(sql string) string {
	var b strings.Builder
	b.Grow(len(sql))
	for i := 0; i < len(sql); {
		switch {
		case sql[i] == '-' && i+1 < len(sql) && sql[i+1] == '-':
			i += 2
			for i < len(sql) && sql[i] != '\n' {
				i++
			}
			b.WriteByte(' ')
		case sql[i] == '/' && i+1 < len(sql) && sql[i+1] == '*':
			i += 2
			for i+1 < len(sql) && !(sql[i] == '*' && sql[i+1] == '/') {
				i++
			}
			if i+1 < len(sql) {
				i += 2
			}
			b.WriteByte(' ')
		case sql[i] == '\'':
			i++
			for i < len(sql) {
				if sql[i] == '\'' {
					if i+1 < len(sql) && sql[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			b.WriteString("''")
		default:
			b.WriteByte(sql[i])
			i++
		}
	}
	return b.String()
}

func sqlQueryArgIndex(methodName string) int {
	if strings.HasSuffix(methodName, "Context") {
		return 1
	}
	return 0
}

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
					idx := sqlQueryArgIndex(ref.Object.Name)
					if idx >= len(call.Args) {
						return
					}
					arg := call.Args[idx]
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
					if text, ok := constantString(pkg.Info, arg); ok && connectionChange.MatchString(stripSQLCommentsAndStrings(text)) {
						r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(call.Pos())}, "%q changes the connection; run it through sqlconn.Change", text)
					}
				}, statements...)
			}
		}
	},
}}
