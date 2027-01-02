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
		Name:  "worker-instructions-have-one-reader-per-row",
		Claim: "Worker and job instructions have one decoder per stored row.",
		Anchors: []invariants.Anchor{
			invariants.Func("internal/workerrecords", "Worker.readInstructions"),
			invariants.Func("internal/worker/jobstate", "Reader.fromRow"),
		},
		Check: workerInstructionReaders,
	},
	{
		Name:  "only-the-effective-worker-round-decides-producer-readiness",
		Claim: "Only the effective producer round determines readiness.",
		Anchors: []invariants.Anchor{
			invariants.Func("internal/worker/jobstate", "Prerequisite"),
			invariants.Func("pkg/api", "WorkerAssignmentState"),
			invariants.Func("pkg/api", "WorkerAssignmentReady"),
			invariants.Func("pkg/api", "WorkerOutputState"),
			invariants.Func("pkg/api", "WorkerOutputReady"),
			invariants.Func("internal/worker/jobstate", "loadWorkerPrerequisites"),
			invariants.Func("internal/worker/jobstate", "Reader.EnqueueJobEventTx"),
			invariants.Func("internal/app", "newBlockedPrerequisites"),
		},
		Check: workerOutputOwner,
	},
	{
		Name:    "sql-queries-guard-json-extract-with-json-valid",
		Claim:   "Stored JSON is validated before extraction.",
		Anchors: []invariants.Anchor{invariants.Dir(queriesDir)},
		Exempt:  reviewedExtractions(),
		Check:   sqlQueriesGuardJSONExtractWithJSONValid,
	},
	{Name: "production-go-does-not-return-err-no-rows", Claim: "Stores translate sql.ErrNoRows before returning to callers.", Anchors: []invariants.Anchor{noRowsDoor}, Check: doesNotReturnErrNoRows},
	{Name: "err-no-rows-is-matched-with-errors-is", Claim: "Code matches sql.ErrNoRows through a wrapper-aware check.", Anchors: []invariants.Anchor{noRowsDoor}, Check: errNoRowsMatchedWithErrorsIs},
	{Name: "production-sql-uses-context-apis", Claim: "Database query and execution calls carry request context.", Anchors: []invariants.Anchor{invariants.Package("internal/db")}, Check: productionSQLUsesContextAPIs},
	{Name: "no-sql-string-interpolation", Claim: "SQL parameters use placeholders instead of format interpolation.", Anchors: []invariants.Anchor{invariants.Func("internal/db", "INPlaceholders")}, Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/recordrelations/released_call.go:statementForCall", Reason: "text that shows an agent the row for an earlier call; the host does not run it, and values are written by SQLText"},
		{Call: "check", Finding: "violation", Key: "internal/recordrelations/released_call.go:WriteOperation.callStatement", Reason: "text that shows an agent the row for an earlier call; the host does not run it, and values are written by SQLText"},
		{Call: "check", Finding: "violation", Key: "internal/recordrelations/released_read.go:ReleasedRead.statement", Reason: "text that shows an agent the query for an earlier call; the host does not run it, and values are written by SQLText"},
	}, Check: noSQLStringInterpolation},
	{Name: "store-layer-has-no-hand-written-sql", Claim: "Store packages access SQL through generated query methods.", Anchors: []invariants.Anchor{invariants.Package("internal/db")}, Check: storeLayerHasNoHandWrittenSQL},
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
					r.ReportAt(res.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(res.Pos())}, "returns sql.ErrNoRows; map it to a typed domain error or (nil, nil)")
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
					r.ReportAt(bin.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(bin.Pos())}, "compares with sql.ErrNoRows; use errors.Is(err, sql.ErrNoRows) or db.IsNoRows(err)")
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
				r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(call.Pos())}, "%s", message)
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
				r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(call.Pos())}, "fmt.Sprintf builds SQL, bind values with ? placeholders (db.INPlaceholders for IN lists)")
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
				r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(call.Pos())}, "inline SQL in a store package, add the query to internal/db/queries and call the generated method")
			}
		}, targets...)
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
	poller := r.FuncDecl("internal/app", "newBlockedPrerequisites")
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
			case "WorkerAssignmentState":
				if inside(owner) {
					return
				}
			case "WorkerPrerequisiteStates":
				if inside(reader) || inside(poller) || inside(events) {
					return
				}
			}
			r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}, "%s bypasses the typed worker observation", name)
		},
			invariants.Identity{Pkg: wire, Name: "WorkerAssignmentState"},
			invariants.Identity{Pkg: wire, Name: "WorkerAssignmentReady"},
			invariants.Identity{Pkg: wire, Name: "WorkerOutputState"},
			invariants.Identity{Pkg: wire, Name: "WorkerOutputReady"},
			invariants.Identity{Pkg: database, Recv: "Queries", Name: "WorkerPrerequisiteStates"},
		)
	}
	for _, name := range []string{"WorkerAssignmentState", "WorkerPrerequisiteStates"} {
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
	register("WorkerJobs", r.FuncDecl("internal/worker/jobstate", "Reader.fromRow"), "FilesJson")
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
				r.ReportAt(sel.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: pkg.Types.Path() + ":" + field.Name() + ":" + owner.Name.Name}, "%s bypasses %s", field.Name(), owner.Name.Name)
				continue
			}
			reads[field]++
		}
	}
	for field, owner := range owners {
		r.Expect(reads[field], owner.Name.Name+" reads "+field.Name())
	}
}
