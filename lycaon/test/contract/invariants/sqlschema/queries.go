package sqlschema

import (
	"go/ast"
	"go/token"
	"regexp"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var queryRules = []invariants.Invariant{
	{Name: "production-go-does-not-return-err-no-rows", Anchors: []invariants.Anchor{noRowsDoor}, Check: doesNotReturnErrNoRows},
	{Name: "err-no-rows-is-matched-with-errors-is", Anchors: []invariants.Anchor{noRowsDoor}, Check: errNoRowsMatchedWithErrorsIs},
	{Name: "production-sql-uses-context-apis", Anchors: []invariants.Anchor{invariants.Package("internal/db")}, Check: productionSQLUsesContextAPIs},
	{Name: "no-sql-string-interpolation", Anchors: []invariants.Anchor{invariants.Func("internal/db", "INPlaceholders")}, Check: noSQLStringInterpolation},
	{Name: "store-layer-has-no-hand-written-sql", Anchors: []invariants.Anchor{invariants.Package("internal/db")}, Check: storeLayerHasNoHandWrittenSQL},
	{
		Name:    "sql-queries-guard-json-extract-with-json-valid",
		Anchors: []invariants.Anchor{invariants.Dir(queriesDir)},
		Exempt: []invariants.Exemption{
			{Key: "approval_review.sql:ApprovalReviewSuppressed", Reason: "pre-existing SQL query outside worker_jobs tracked for follow-up"},
			{Key: "briefing_evidence.sql:BriefingActionOutput", Reason: "pre-existing SQL query outside worker_jobs tracked for follow-up"},
			{Key: "briefing_evidence.sql:BriefingCallResult", Reason: "pre-existing SQL query outside worker_jobs tracked for follow-up"},
			{Key: "briefing_evidence.sql:BriefingResultsBetween", Reason: "pre-existing SQL query outside worker_jobs tracked for follow-up"},
			{Key: "briefing_evidence.sql:BriefingWorkerFinalOutput", Reason: "pre-existing SQL query outside worker_jobs tracked for follow-up"},
			{Key: "briefings.sql:BriefingApprovedRationale", Reason: "pre-existing SQL query outside worker_jobs tracked for follow-up"},
			{Key: "evidence_records.sql:FindSourceDeliveryHandle", Reason: "pre-existing SQL query outside worker_jobs tracked for follow-up"},
			{Key: "finding_ledger.sql:CountFindingLedger", Reason: "extracts from bound sqlc.arg filter JSON rather than a stored column"},
			{Key: "finding_ledger.sql:ListFindingLedger", Reason: "extracts from bound sqlc.arg filter JSON rather than a stored column"},
			{Key: "session_workflows.sql:ListUnfinishedBlueprintLaunches", Reason: "pre-existing SQL query outside worker_jobs tracked for follow-up"},
			{Key: "turn_recovery.sql:ListUnpublishedTurnAttempts", Reason: "pre-existing SQL query outside worker_jobs tracked for follow-up"},
		},
		Check: sqlQueriesGuardJSONExtractWithJSONValid,
	},
}

var noRowsDoor = invariants.Func("internal/db", "IsNoRows")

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
					r.ReportAt(res.Pos(), "returns sql.ErrNoRows; map it to a typed domain error or (nil, nil)")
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
					r.ReportAt(bin.Pos(), "compares with sql.ErrNoRows; use errors.Is(err, sql.ErrNoRows) or db.IsNoRows(err)")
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

// Request-path SQL passes its context: a literal SQL string goes to
// ExecContext, QueryContext or QueryRowContext.
func productionSQLUsesContextAPIs(r *invariants.Run) {
	for _, f := range production(r) {
		invariants.CallExprs(f.Syntax(), func(call *ast.CallExpr) {
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || len(call.Args) == 0 {
				return
			}
			switch sel.Sel.Name {
			case "Exec", "Query", "QueryRow":
			default:
				return
			}
			if res := r.ResolveCall(f, call); res.IsResolved() && res.Object.Pkg == "syscall" {
				return
			}
			if lit, ok := call.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
				r.ReportAt(call.Pos(), "use %sContext(ctx, …) instead of %s", sel.Sel.Name, sel.Sel.Name)
			}
		})
	}
}

var sqlInFormat = regexp.MustCompile(`(?i)(select\s|insert\s+into|update\s|delete\s+from|\swhere\s|\svalues\s*\()`)

// SQL is never built with fmt.Sprintf: dynamic shape comes from sqlc
// toggles, or from constant fragments plus db.INPlaceholders with bound
// parameters.
func noSQLStringInterpolation(r *invariants.Run) {
	sprintf := invariants.Identity{Pkg: "fmt", Name: "Sprintf"}
	for _, f := range production(r) {
		r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
			if ref.Use != invariants.RefCall {
				return
			}
			call := ref.Node.(*ast.CallExpr)
			if len(call.Args) == 0 {
				return
			}
			if lit, ok := call.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING && sqlInFormat.MatchString(lit.Value) {
				r.ReportAt(call.Pos(), "fmt.Sprintf builds SQL; bind values with ? placeholders (db.INPlaceholders for IN lists)")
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
	for _, f := range r.GoFiles(invariants.Production, storePackages...) {
		invariants.CallExprs(f.Syntax(), func(call *ast.CallExpr) {
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || len(call.Args) == 0 {
				return
			}
			switch sel.Sel.Name {
			case "ExecContext", "QueryContext", "QueryRowContext":
			default:
				return
			}
			query := call.Args[len(call.Args)-1]
			if len(call.Args) >= 2 {
				query = call.Args[1]
			}
			if lit, ok := query.(*ast.BasicLit); ok && lit.Kind == token.STRING {
				r.ReportAt(call.Pos(), "inline SQL in a store package; add the query to internal/db/queries and call the generated method")
			}
		})
	}
}
