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
	{
		Name: "worker-instructions-have-one-reader-per-row",
		Anchors: []invariants.Anchor{
			invariants.Func("internal/workerrecords", "Worker.readInstructions"),
			invariants.Func("internal/worker/jobstate", "Reader.FromRow"),
		},
		Check: workerInstructionReaders,
	},
	{
		Name: "only-the-effective-worker-round-decides-producer-readiness",
		Anchors: []invariants.Anchor{
			invariants.Func("internal/worker/jobstate", "Prerequisite"),
			invariants.Func("pkg/api", "WorkerOutputState"),
			invariants.Func("pkg/api", "WorkerOutputReady"),
			invariants.Func("internal/worker/jobstate", "loadWorkerPrerequisites"),
			invariants.Func("internal/worker/jobstate", "Reader.EnqueueJobEventTx"),
			invariants.Func("internal/app", "serveBuilder.blockedPrerequisites"),
			invariants.Func("internal/worker", "latestAcceptedReport"),
		},
		Check: workerOutputOwner,
	},
	{Name: "production-go-does-not-return-err-no-rows", Anchors: []invariants.Anchor{noRowsDoor}, Check: doesNotReturnErrNoRows},
	{Name: "err-no-rows-is-matched-with-errors-is", Anchors: []invariants.Anchor{noRowsDoor}, Check: errNoRowsMatchedWithErrorsIs},
	{Name: "production-sql-uses-context-apis", Anchors: []invariants.Anchor{invariants.Package("internal/db")}, Check: productionSQLUsesContextAPIs},
	{Name: "no-sql-string-interpolation", Anchors: []invariants.Anchor{invariants.Func("internal/db", "INPlaceholders")}, Check: noSQLStringInterpolation},
	{Name: "store-layer-has-no-hand-written-sql", Anchors: []invariants.Anchor{invariants.Package("internal/db")}, Check: storeLayerHasNoHandWrittenSQL},
	{
		Name:    "sql-queries-guard-json-extract-with-json-valid",
		Anchors: []invariants.Anchor{invariants.Dir(queriesDir)},
		Exempt:  reviewedExtractions(),
		Check:   sqlQueriesGuardJSONExtractWithJSONValid,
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

// Observers of a dependent must use its recorded dependency states. A second
// read of a producer can cross a round transition and undo that observation.
func workerOutputOwner(r *invariants.Run) {
	const wire = "github.com/lycaon/lycaon/pkg/api"
	const database = "github.com/lycaon/lycaon/internal/db"
	owner := r.FuncDecl("internal/worker/jobstate", "Prerequisite")
	reader := r.FuncDecl("internal/worker/jobstate", "loadWorkerPrerequisites")
	events := r.FuncDecl("internal/worker/jobstate", "Reader.EnqueueJobEventTx")
	poller := r.FuncDecl("internal/app", "serveBuilder.blockedPrerequisites")
	report := r.FuncDecl("internal/worker", "latestAcceptedReport")
	reads := map[string]int{}
	for _, f := range production(r) {
		if !f.Imports(wire) && !f.Imports(database) {
			continue
		}
		r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
			inside := func(fn *ast.FuncDecl) bool { return fn.Pos() <= ref.Pos && ref.Pos < fn.End() }
			name := ref.Object.Name
			reads[name]++
			switch name {
			case "WorkerOutputState":
				if inside(owner) {
					return
				}
			case "WorkerPrerequisiteStates":
				if inside(reader) || inside(poller) || inside(events) {
					return
				}
			case "LatestAcceptedWorkerReport":
				if inside(report) {
					return
				}
			}
			r.ReportAt(ref.Pos, "%s bypasses the typed worker observation", name)
		},
			invariants.Identity{Pkg: wire, Name: "WorkerOutputState"},
			invariants.Identity{Pkg: wire, Name: "WorkerOutputReady"},
			invariants.Identity{Pkg: database, Recv: "Queries", Name: "WorkerPrerequisiteStates"},
			invariants.Identity{Pkg: database, Recv: "Queries", Name: "LatestAcceptedWorkerReport"},
		)
	}
	for _, name := range []string{"WorkerOutputState", "WorkerPrerequisiteStates", "LatestAcceptedWorkerReport"} {
		r.Expect(reads[name], name+" observations")
	}
}

// Match the generated fields themselves, so aliases, embedded rows and
// pointers cannot introduce a second reader with different damage handling.
func workerInstructionReaders(r *invariants.Run) {
	database := r.TypedPackage("internal/db").Types
	owners := map[types.Object]*ast.FuncDecl{}
	register := func(row string, owner *ast.FuncDecl, fields ...string) {
		obj := database.Scope().Lookup(row)
		if obj == nil {
			r.Fatalf("missing row %s", row)
		}
		for _, name := range fields {
			field, _, _ := types.LookupFieldOrMethod(obj.Type(), false, database, name)
			if field == nil {
				r.Fatalf("missing field %s.%s", row, name)
			}
			owners[field] = owner
		}
	}
	register("Workers", r.FuncDecl("internal/workerrecords", "Worker.readInstructions"), "CharterJson", "FilesJson", "CriteriaJson")
	register("WorkerJobs", r.FuncDecl("internal/worker/jobstate", "Reader.FromRow"), "FilesJson")
	reads := map[types.Object]int{}
	for _, pkg := range r.TypedPackages("internal") {
		if pkg.Types == database {
			continue
		}
		for sel, use := range pkg.Info.Selections {
			field := use.Obj()
			owner := owners[field]
			if owner == nil {
				continue
			}
			if sel.Pos() < owner.Pos() || sel.Pos() >= owner.End() {
				r.ReportAt(sel.Pos(), "%s bypasses %s", field.Name(), owner.Name.Name)
				continue
			}
			reads[field]++
		}
	}
	for field, owner := range owners {
		r.Expect(reads[field], owner.Name.Name+" reads "+field.Name())
	}
}
