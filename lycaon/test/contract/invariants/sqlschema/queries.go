package sqlschema

import (
	"go/ast"
	"go/token"
	"go/types"
	"regexp"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var queryRules = []invariants.Invariant{
	{Name: "production-go-does-not-return-err-no-rows", Claim: "Stores translate sql.ErrNoRows before returning to callers.", Anchors: []invariants.Anchor{noRowsDoor}, Check: doesNotReturnErrNoRows},
	{Name: "err-no-rows-is-matched-with-errors-is", Claim: "Code matches sql.ErrNoRows through a wrapper-aware check.", Anchors: []invariants.Anchor{noRowsDoor}, Check: errNoRowsMatchedWithErrorsIs},
	{Name: "production-sql-uses-context-apis", Claim: "Database query and execution calls carry request context.", Anchors: []invariants.Anchor{invariants.Package("internal/db")}, Check: productionSQLUsesContextAPIs},
	{Name: "no-sql-string-interpolation", Claim: "SQL parameters use placeholders instead of format interpolation.", Anchors: []invariants.Anchor{invariants.Func("internal/db", "INPlaceholders")}, Check: noSQLStringInterpolation},
	{Name: "read-snapshots-begin-on-the-readers", Claim: "A read snapshot of the store begins through db.BeginReadSnapshot, which leaves the single writer connection free.", Anchors: []invariants.Anchor{readSnapshotDoor}, Exempt: []invariants.Exemption{
		{Key: "internal/db/store.go:BeginReadSnapshot", Reason: "serves a handle that has no reader pool"},
	}, Check: readSnapshotsBeginOnTheReaders},
	{Name: "store-layer-has-no-hand-written-sql", Claim: "Store packages access SQL through generated query methods.", Anchors: []invariants.Anchor{invariants.Package("internal/db")}, Check: storeLayerHasNoHandWrittenSQL},
}

var (
	noRowsDoor       = invariants.Func("internal/db", "IsNoRows")
	readSnapshotDoor = invariants.Func("internal/db", "BeginReadSnapshot")
)

// production lists the production Go of internal/ outside sqlc output.
func production(r *invariants.Run) []*invariants.GoFile {
	return r.GoFiles(func(f *invariants.GoFile) bool { return !f.IsTest && !strings.HasSuffix(f.Rel, ".sql.go") }, "internal")
}

// A store maps sql.ErrNoRows to a typed domain error or (nil, nil).
func doesNotReturnErrNoRows(r *invariants.Run) {
	errNoRows := invariants.Identity{Pkg: "database/sql", Name: "ErrNoRows"}
	for _, f := range production(r) {
		if !f.Imports("database/sql") {
			continue
		}
		ast.Inspect(f.Syntax(), func(n ast.Node) bool {
			ret, ok := n.(*ast.ReturnStmt)
			if !ok {
				return true
			}
			for _, res := range ret.Results {
				if isErrNoRows(r, f, res, errNoRows) {
					r.ReportAt(res.Pos(), f.Site(res.Pos()), "returns sql.ErrNoRows; map it to a typed domain error or (nil, nil)")
				}
			}
			return true
		})
	}
}

// Wrapped errors hide ErrNoRows from ==; match it with errors.Is or
// db.IsNoRows.
func errNoRowsMatchedWithErrorsIs(r *invariants.Run) {
	errNoRows := invariants.Identity{Pkg: "database/sql", Name: "ErrNoRows"}
	for _, f := range production(r) {
		if !f.Imports("database/sql") {
			continue
		}
		ast.Inspect(f.Syntax(), func(n ast.Node) bool {
			bin, ok := n.(*ast.BinaryExpr)
			if !ok || bin.Op != token.EQL && bin.Op != token.NEQ {
				return true
			}
			for _, side := range []ast.Expr{bin.X, bin.Y} {
				if isErrNoRows(r, f, side, errNoRows) {
					r.ReportAt(bin.Pos(), f.Site(bin.Pos()), "compares with sql.ErrNoRows; use errors.Is(err, sql.ErrNoRows) or db.IsNoRows(err)")
				}
			}
			return true
		})
	}
}

func isErrNoRows(r *invariants.Run, f *invariants.GoFile, expr ast.Expr, target invariants.Identity) bool {
	matched := false
	r.RefsTo(f, expr, func(ref invariants.Reference) {
		if ref.Node == ast.Unparen(expr) {
			matched = true
		}
	}, target)
	return matched
}

// Store.BeginTx takes the one writer connection, for a read-only transaction too.
func readSnapshotsBeginOnTheReaders(r *invariants.Run) {
	const db = "github.com/lycaon/lycaon/internal/db"
	begin := []invariants.Identity{{Pkg: db, Recv: "Handle", Name: "BeginTx"}, {Pkg: db, Recv: "Store", Name: "BeginTx"}}
	for _, f := range production(r) {
		r.CallsTo(f, f.Syntax(), invariants.AcceptUse("a method value begins no transaction"), func(call *ast.CallExpr, _ invariants.Identity) {
			r.RefsTo(f, r.Argument(call, 1), func(ref invariants.Reference) {
				r.ReportAt(call.Pos(), f.Site(call.Pos()), "begins a read on the store's writer; use db.BeginReadSnapshot")
			}, invariants.Identity{Pkg: "database/sql", Name: "TxOptions"})
		}, begin...)
	}
}

// DB and Tx take query text. A prepared Stmt takes only bound values.
func sqlCalls(context bool) []invariants.Identity {
	const db = "github.com/lycaon/lycaon/internal/db"
	var targets []invariants.Identity
	for _, name := range []string{"Exec", "Query", "QueryRow"} {
		if context {
			name += "Context"
			for _, recv := range []string{"DBTX", "Store"} {
				targets = append(targets, invariants.Identity{Pkg: db, Recv: recv, Name: name})
			}
			targets = append(targets, invariants.Identity{Pkg: "database/sql", Recv: "Conn", Name: name})
		}
		for _, recv := range []string{"DB", "Tx"} {
			targets = append(targets, invariants.Identity{Pkg: "database/sql", Recv: recv, Name: name})
		}
	}
	return targets
}

// A method expression takes the receiver as an extra first argument.
func sqlArgument(r *invariants.Run, f *invariants.GoFile, call *ast.CallExpr, index int) ast.Expr {
	if sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok {
		if pkg := r.Types().Packages[f.Pkg]; pkg != nil {
			if method := pkg.Info.Selections[sel]; method != nil && method.Kind() == types.MethodExpr {
				index++
			}
		}
	}
	return r.Argument(call, index)
}

// Request-path SQL always carries context, including queries assembled at
// runtime. Interpolation is a separate finding at the formatter.
func productionSQLUsesContextAPIs(r *invariants.Run) {
	targets := sqlCalls(false)
	for _, f := range production(r) {
		r.CallsTo(f, f.Syntax(), invariants.AcceptUse("a method value does not execute a query"), func(call *ast.CallExpr, id invariants.Identity) {
			message := "use " + id.Name + "Context(ctx, …) instead of " + id.Name
			if _, status := r.StringValue(f, sqlArgument(r, f, call, 0), invariants.ReportUse(message)); status == invariants.StringConstant {
				r.ReportAt(call.Pos(), f.Site(call.Pos()), "%s", message)
			}
		}, targets...)
	}
}

var sqlInFormat = regexp.MustCompile(`(?i)(select\s|insert\s+into|update\s|delete\s+from|\swhere\s|\svalues\s*\()`)

// SQL is never built with fmt.Sprintf: dynamic shape comes from sqlc
// toggles, or from constant fragments plus db.INPlaceholders with bound
// parameters.
func noSQLStringInterpolation(r *invariants.Run) {
	sprintf := invariants.Identity{Pkg: "fmt", Name: "Sprintf"}
	for _, f := range production(r) {
		r.CallsTo(f, f.Syntax(), invariants.AcceptUse("a formatter value supplies no SQL"), func(call *ast.CallExpr, _ invariants.Identity) {
			format, status := r.StringValue(f, r.Argument(call, 0), invariants.AcceptUse("a runtime format cannot be identified as SQL"))
			if status == invariants.StringConstant && sqlInFormat.MatchString(format) {
				r.ReportAt(call.Pos(), f.Site(call.Pos()), "fmt.Sprintf builds SQL, bind values with ? placeholders (db.INPlaceholders for IN lists)")
			}
		}, sprintf)
	}
}

// storePackages persist through generated sqlc query methods.
var storePackages = []string{
	"internal/call",
	"internal/findings",
	"internal/hitl",
	"internal/progress",
	"internal/scan",
	"internal/session/store",
	"internal/worker",
	"internal/workflow",
}

// A store package passes generated query identifiers, never inline SQL.
func storeLayerHasNoHandWrittenSQL(r *invariants.Run) {
	targets := sqlCalls(true)
	for _, f := range r.GoFiles(invariants.Production, storePackages...) {
		r.CallsTo(f, f.Syntax(), invariants.AcceptUse("a method value contains no query"), func(call *ast.CallExpr, _ invariants.Identity) {
			query := sqlArgument(r, f, call, 1)
			if _, status := r.StringValue(f, query, invariants.AcceptUse("runtime query selection does not itself declare fixed SQL")); status == invariants.StringConstant {
				r.ReportAt(call.Pos(), f.Site(call.Pos()), "inline SQL in a store package, add the query to internal/db/queries and call the generated method")
			}
		}, targets...)
	}
}
