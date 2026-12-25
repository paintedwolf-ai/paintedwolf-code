package forbiddencalls

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"strings"

	"github.com/paintedwolf-ai/snib"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var approvals = []invariants.Invariant{{
	Name:    "recommended-option-set-in-plan-construction",
	Claim:   "The approval face is computed only by plan construction, refacing and the checkpoint wire projection.",
	Anchors: []invariants.Anchor{invariants.Decl("internal/hitl", "ApprovalPlan.RecommendedOptionID")},
	Exempt: []invariants.Exemption{
		{Key: "internal/hitl/approval_plan.go:NewApprovalPlanWithPathSubjects", Reason: "plan construction"},
		{Key: "internal/hitl/checkpoint_wire.go:wireApprovalPlan", Reason: "checkpoint wire projection"},
		{Key: "internal/hitl/approval_offers.go:refaceAfterFilter", Reason: "refacing after the option filter"},
	},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal") {
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				var at ast.Node
				switch node := n.(type) {
				case *ast.KeyValueExpr:
					if key, ok := node.Key.(*ast.Ident); ok && key.Name == "RecommendedOptionID" {
						at = node
					}
				case *ast.AssignStmt:
					for _, lhs := range node.Lhs {
						if sel, ok := lhs.(*ast.SelectorExpr); ok && sel.Sel.Name == "RecommendedOptionID" {
							at = node
						}
					}
				}
				if at != nil {
					r.ReportAt(at.Pos(), f.Site(at.Pos()), "writes RecommendedOptionID outside approval plan construction")
				}
				return true
			})
		}
	},
}, {
	Name:    "approval-postures-come-from-the-parser",
	Claim:   "Host code names a posture by a constant of the gate package; any other value comes from gate.ParsePosture or decoding, which refuse unknown tokens.",
	Anchors: []invariants.Anchor{invariants.Decl("internal/gate", "Posture"), invariants.Func("internal/gate", "ParsePosture")},
	Exempt: []invariants.Exemption{
		{Key: "internal/gate/posture.go:ParsePosture", Reason: "converts the token and refuses it unless it is registered"},
	},
	Check: checkPostures,
}}

func checkPostures(r *invariants.Run) {
	const unchecked = "a posture that no parser checked; use a constant of the gate package or gate.ParsePosture"
	gate := r.TypedPackage("internal/gate")
	posture := gate.Types.Scope().Lookup("Posture").Type()
	reaches := map[*types.Package]bool{gate.Types: true}
	for _, pkg := range r.TypedPackages(invariants.Source...) {
		if !dependsOn(pkg.Types, reaches) {
			continue
		}
		for _, f := range pkg.Files {
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				if decl, ok := n.(*ast.GenDecl); ok && decl.Tok == token.CONST && pkg == gate {
					return false
				}
				expr, ok := n.(ast.Expr)
				if !ok {
					return true
				}
				uncheckedPosture, settled := postureSource(pkg.Info, expr, posture)
				if uncheckedPosture {
					r.ReportAt(expr.Pos(), f.Site(expr.Pos()), unchecked)
				}
				return !settled
			})
		}
	}
	built := builtFiles(r)
	for _, f := range r.GoFiles(invariants.Production, invariants.Source...) {
		if built[f.Rel] || !f.Imports(gate.Path) {
			continue
		}
		// Without types only a conversion shows that a value is a posture.
		invariants.CallExprs(f.Syntax(), func(call *ast.CallExpr) {
			if id, ok := r.Qualified(f, call.Fun); ok && id.Is(gate.Path, "Posture") {
				r.ReportAt(call.Pos(), f.Site(call.Pos()), unchecked)
			}
		})
	}
}

// postureSource reports whether expr makes a posture without a check, and
// whether the parts of expr need no look of their own.
func postureSource(info *types.Info, expr ast.Expr, posture types.Type) (unchecked, settled bool) {
	if call, ok := expr.(*ast.CallExpr); ok && info.Types[call.Fun].IsType() && len(call.Args) == 1 {
		made := types.Identical(pointee(info.TypeOf(call.Fun)), posture) && !types.Identical(pointee(info.TypeOf(call.Args[0])), posture)
		return made, made
	}
	typed := info.Types[expr]
	if typed.Value == nil || !types.Identical(typed.Type, posture) {
		return false, false
	}
	if constant.StringVal(typed.Value) == "" {
		return false, true
	}
	var name *ast.Ident
	switch e := ast.Unparen(expr).(type) {
	case *ast.Ident:
		name = e
	case *ast.SelectorExpr:
		name = e.Sel
	default:
		return true, true
	}
	// A constant declared as a posture is checked where it is declared.
	return !types.Identical(info.Uses[name].Type(), posture), true
}

var concurrency = []invariants.Invariant{{
	Name:  "loop-admission-deps-read-through-accessor",
	Claim: "Admission.deps is written by setDeps during a prompt turn while host wake paths read it, so reads go through loopDeps under depsMu.",
	Anchors: []invariants.Anchor{
		invariants.Decl("internal/coordinator/loopwake", "Admission.deps"),
		invariants.Func("internal/coordinator/loopwake", "Admission.loopDeps"),
		invariants.Func("internal/coordinator/loopwake", "Admission.setDeps"),
	},
	Exempt: []invariants.Exemption{
		{Key: "internal/coordinator/loopwake/admission.go:loopDeps", Reason: "reads under depsMu"},
		{Key: "internal/coordinator/loopwake/admission.go:setDeps", Reason: "writes under depsMu"},
	},
	Check: func(r *invariants.Run) {
		deps := fieldOf(r, "internal/coordinator/loopwake", "Admission", "deps")
		pkg := r.TypedPackage("internal/coordinator/loopwake")
		for _, f := range pkg.Files {
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				if sel, ok := n.(*ast.SelectorExpr); ok && pkg.Info.Uses[sel.Sel] == deps.object {
					r.ReportAt(sel.Pos(), f.Site(sel.Pos()), "uses Admission.deps without depsMu; take a snapshot with loopDeps()")
				}
				return true
			})
		}
	},
}}

var isolation = []invariants.Invariant{{
	Name:    "isolation-codes-have-one-registry",
	Claim:   "Isolation codes come from the outcome registry's constants.",
	Anchors: []invariants.Anchor{invariants.GoPath("internal/isolation/outcomes.go")},
	Exempt: []invariants.Exemption{
		{Key: "internal/policycode/codes.generated.go", Reason: "generated from the catalog and supplies the registry's code values"},
		{Key: "internal/policycode/stock.generated.go", Reason: "generated from the catalog and lists every stock code"},
	},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal") {
			invariants.StringLits(f.Syntax(), func(lit *ast.BasicLit, value string) {
				if strings.HasPrefix(value, "SANDBOX_") || strings.HasPrefix(value, "REMOTE_PACKAGE_EXECUTION_") {
					r.ReportAt(lit.Pos(), f.Rel, "isolation code %s outside internal/isolation/outcomes.go", value)
				}
			})
		}
	},
}, {
	Name:    "approval-plane-has-no-system-deny",
	Claim:   "Approval verdicts stay silent handling or a human ask; the control plane and human rules are the only hard denies.",
	Anchors: []invariants.Anchor{invariants.Decl("internal/gate", "Verdict"), invariants.Decl("internal/hitl", "ApprovalResult.Denied")},
	Exempt: []invariants.Exemption{
		{Key: "internal/settings/rule_gate.go:deniedByRules", Reason: "a human policy rule denies"},
		{Key: "internal/settings/rule_gate.go:controlPlaneDenyResult", Reason: "the control plane is the one path-shaped hard deny"},
	},
	Check: func(r *invariants.Run) {
		gate := r.TypedPackage("internal/gate").Types
		var verdicts []snib.Item
		for _, name := range gate.Scope().Names() {
			if c, ok := gate.Scope().Lookup(name).(*types.Const); ok {
				if named, ok := c.Type().(*types.Named); ok && named.Obj().Name() == "Verdict" && named.Obj().Pkg() == gate {
					verdicts = append(verdicts, snib.GoItem(name, c.Pos()))
				}
			}
		}
		r.Agree(
			snib.Side{Name: "allowed verdicts", Items: invariants.ValuesAt(r.Declaration("internal/gate", "Verdict").Pos, []string{"Ask", "Silent"})},
			snib.Side{Name: "gate.Verdict constants", Items: verdicts},
		)
		denials := map[string]bool{}
		fieldWrites(r, []structField{fieldOf(r, "internal/hitl", "ApprovalResult", "Denied")}, func(w fieldWrite) {
			if w.value != nil && constantFalse(infoOf(w.pkg), w.value) {
				return
			}
			site := w.file.Site(w.pos)
			if denials[site] {
				r.ReportAt(w.pos, site+":duplicate", "more than one hard deny")
			}
			denials[site] = true
			r.ReportAt(w.pos, site, "can set ApprovalResult.Denied outside human policy and control-plane enforcement; leave the action silent or ask")
		})
	},
}}

const bootRecoveryPkg = "github.com/lycaon/lycaon/internal/bootrecovery"

var bootRecovery = []invariants.Invariant{{
	Name:    "startup-recovery-runs-through-the-registry",
	Claim:   "Startup recovery registers a bootrecovery.Entry: ordering and failure policy belong to the registry.",
	Anchors: []invariants.Anchor{invariants.Decl("internal/bootrecovery", "Entry")},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal/app") {
			var stack []ast.Node
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				if n == nil {
					stack = stack[:len(stack)-1]
					return true
				}
				if call, ok := n.(*ast.CallExpr); ok {
					name := invariants.CalleeName(call)
					if (strings.HasPrefix(name, "Recover") || strings.HasPrefix(name, "runRecover")) &&
						!insideEntry(r, f, stack) {
						r.ReportAt(call.Pos(), f.Site(call.Pos()), "calls %s inline; register a bootrecovery.Entry", name)
					}
				}
				stack = append(stack, n)
				return true
			})
		}
	},
}}

func isRecoveryEntry(r *invariants.Run, f *invariants.GoFile, lit *ast.CompositeLit) bool {
	if invariants.TypeName(lit.Type) != "Entry" {
		return false
	}
	id, ok := r.Qualified(f, lit.Type)
	return ok && id.Is(bootRecoveryPkg, "Entry")
}

func insideEntry(r *invariants.Run, f *invariants.GoFile, stack []ast.Node) bool {
	for _, n := range stack {
		if lit, ok := n.(*ast.CompositeLit); ok && isRecoveryEntry(r, f, lit) {
			return true
		}
	}
	return false
}

var person = []invariants.Invariant{{
	Name:    "acting-fallback-only-for-admitted-authorship",
	Claim:   "Only admitted authorship falls back to the host's person; a decision uses people.Deciding and refuses without a caller.",
	Anchors: []invariants.Anchor{invariants.Func("internal/people", "Acting"), invariants.Func("internal/people", "Deciding")},
	Exempt: []invariants.Exemption{
		{Key: "internal/session/store:sqlSessions.CreateWithStatus", Reason: "a root chat the host opens belongs to the host's person"},
		{Key: "internal/session/store:sqlSessions.CreateReserved", Reason: "a reserved root chat uses the same admitted ownership as other root chats"},
		{Key: "internal/session/transcript:Service.PromptAuthor", Reason: "a prompt without an admission receipt is authored by its request's caller"},
		{Key: "internal/session/submissions:Service.admitPrompt", Reason: "a user prompt admission names its request's caller"},
		{Key: "internal/editordoc:authorshipTracker.personActor", Reason: "editor transitions are authored by their client's person"},
		{Key: "internal/sourceledger:Store.operationPerson", Reason: "user-origin source operations without an explicit person"},
		{Key: "internal/projectsource:SourceMutationJournal.insertWith", Reason: "user file mutations journal their person"},
	},
	Check: func(r *invariants.Run) {
		acting := invariants.Identity{Pkg: "github.com/lycaon/lycaon/internal/people", Name: "Acting"}
		for _, f := range r.GoFiles(invariants.Production, invariants.Source...) {
			f.Funcs(func(fn *ast.FuncDecl) {
				key := f.Dir + ":" + invariants.FuncName(fn)
				r.RefsTo(f, fn.Body, func(ref invariants.Reference) {
					r.ReportAt(ref.Pos, key, "people.Acting credits the host's person outside admitted authorship")
				}, acting)
			})
		}
	},
}, {
	Name:  "state-changing-routes-record-the-person-action",
	Claim: "State-changing routes of internal/api and the packages below it register through registerV1Operation, which records the person action.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/api", "Server.registerV1Operation"),
		invariants.Func("internal/api", "registerRootOperation"),
	},
	Exempt: []invariants.Exemption{
		{Key: "internal/api/harness_control.go:registerHarnessRoutes", Reason: "harness control plane for driven test stacks"},
		{Key: "internal/api/harness_preparation.go:registerHarnessPreparation", Reason: "harness preparation for driven test stacks"},
		{Key: "internal/api/operation_registration.go:registerV1Operation", Reason: "records the person action before dispatch"},
		{Key: "internal/api/operation_registration.go:registerRootOperation", Reason: "root-operations-are-reads checks the method of each supplied operation"},
	},
	Check: func(r *invariants.Run) {
		decl := r.Declaration("internal/api", "Server.registerV1Operation")
		fn := r.FuncDecl("internal/api", "Server.registerV1Operation")
		records := false
		r.CallsTo(decl.File, fn.Body, invariants.AcceptUse("only a call establishes recording"), func(*ast.CallExpr, invariants.Identity) {
			records = true
		}, invariants.Identity{Pkg: "github.com/lycaon/lycaon/internal/api", Recv: "Server", Name: "recordPersonAction"})
		if !records {
			r.ReportAt(fn.Pos(), decl.File.Site(fn.Pos())+":record", "registerV1Operation must wrap every handler with recordPersonAction")
		}
		for _, f := range r.GoFiles(invariants.Production, "internal/api") {
			invariants.CallExprs(f.Syntax(), func(call *ast.CallExpr) {
				if registersStateChangingRoute(r, f, call) {
					r.ReportAt(call.Pos(), f.Site(call.Pos()), "registers a state-changing route outside registerV1Operation")
				}
			})
		}
	},
}, {
	Name:    "root-operations-are-reads",
	Claim:   "Unauthenticated root operations bypass caller binding, so they read.",
	Anchors: []invariants.Anchor{invariants.Func("internal/api", "registerRootOperation"), invariants.Decl("internal/api", "generatedOperation.Method")},
	Check: func(r *invariants.Run) {
		files := r.GoFiles(invariants.Production, "internal/api")
		methods := map[string]string{}
		for _, f := range files {
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				value, ok := n.(*ast.ValueSpec)
				if !ok || len(value.Names) != 1 || len(value.Values) != 1 {
					return true
				}
				lit, ok := value.Values[0].(*ast.CompositeLit)
				if !ok || invariants.TypeName(lit.Type) != "generatedOperation" {
					return true
				}
				for _, elt := range lit.Elts {
					if kv, ok := elt.(*ast.KeyValueExpr); ok {
						if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "Method" {
							methods[value.Names[0].Name], _ = r.StringValue(f, kv.Value, invariants.AcceptUse("root registrations reject any method that cannot be proved GET"))
						}
					}
				}
				return true
			})
		}
		r.Expect(len(methods), "generated operations")
		registerRoot := invariants.Identity{Pkg: "github.com/lycaon/lycaon/internal/api", Name: "registerRootOperation"}
		for _, f := range files {
			r.CallsTo(f, f.Syntax(), invariants.ReportUse("registerRootOperation used as a value, its arguments cannot be checked"), func(call *ast.CallExpr, _ invariants.Identity) {
				if len(call.Args) < 2 {
					return
				}
				op, ok := call.Args[1].(*ast.Ident)
				if !ok {
					r.ReportAt(call.Pos(), f.Site(call.Pos()), "registerRootOperation takes a generated operation variable")
				} else if methods[op.Name] != "GET" {
					r.ReportAt(call.Pos(), f.Site(call.Pos()), "%s is %q; root operations must be reads", op.Name, methods[op.Name])
				}
			}, registerRoot)
		}
	},
}}

// A non-GET or unknown method may change state. Handle and Mount accept every
// method. Check the receiver first: a store's Put or Delete is no route.
func registersStateChangingRoute(r *invariants.Run, f *invariants.GoFile, call *ast.CallExpr) bool {
	name := invariants.CalleeName(call)
	if !contains([]string{"Post", "Put", "Patch", "Delete", "Method", "MethodFunc", "Handle", "HandleFunc", "Mount"}, name) {
		return false
	}
	id := r.ResolveCall(f, call).Object
	if id.Pkg != "github.com/go-chi/chi/v5" || id.Recv != "Router" && id.Recv != "Mux" {
		return false
	}
	first, status := r.StringValue(f, r.Argument(call, 0), invariants.AcceptUse("unknown methods and paths are treated as possible mutations below"))
	if status != invariants.StringConstant {
		return true
	}
	if name == "Method" || name == "MethodFunc" {
		return !strings.EqualFold(first, "GET")
	}
	return strings.HasPrefix(first, "/")
}
