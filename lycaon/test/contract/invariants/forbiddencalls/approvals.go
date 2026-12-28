package forbiddencalls

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var approvals = []invariants.Invariant{{
	// The approval face is computed only by plan construction, refacing and
	// the checkpoint wire projection.
	Name:    "recommended-option-set-in-plan-construction",
	Claim:   "The approval face is computed only by plan construction, refacing and the checkpoint wire projection.",
	Anchors: []invariants.Anchor{invariants.Decl("internal/hitl", "ApprovalPlan.RecommendedOptionID")},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/hitl/approval_plan.go", Reason: "plan construction"},
		{Call: "check", Finding: "violation", Key: "internal/hitl/checkpoint_wire.go", Reason: "checkpoint wire projection"},
		{Call: "check", Finding: "violation", Key: "internal/hitl/approval_offers.go:(*ApprovalPlan).refaceAfterFilter", Reason: "refacing after the option filter"},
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
				if at != nil && !r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: f.Rel}) && !r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: f.Site(at.Pos())}) {
					r.ReportAt(at.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(at.Pos())}, "writes RecommendedOptionID outside approval plan construction")
				}
				return true
			})
		}
	},
}, {
	// A posture reaches host code only through gate.ParsePosture or decoding,
	// both of which refuse unknown tokens.
	Name:    "approval-postures-come-from-the-parser",
	Claim:   "A posture reaches host code only through gate.ParsePosture or decoding, both of which refuse unknown tokens.",
	Anchors: []invariants.Anchor{invariants.Decl("internal/gate", "Posture"), invariants.Func("internal/gate", "ParsePosture")},
	Check: func(r *invariants.Run) {
		const gate = "github.com/lycaon/lycaon/internal/gate"
		for _, f := range r.GoFiles(invariants.Production, invariants.Source...) {
			if !f.Imports(gate) {
				continue
			}
			invariants.CallExprs(f.Syntax(), func(call *ast.CallExpr) {
				if len(call.Args) != 1 || invariants.CalleeName(call) != "Posture" {
					return
				}
				if id, ok := r.Qualified(f, call.Fun); ok && id.Is(gate, "Posture") {
					r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(call.Pos())}, "gate.Posture(...) conversion carries an unchecked token; use gate.ParsePosture")
				}
			})
		}
	},
}}

var concurrency = []invariants.Invariant{{
	// Admission.deps is written by setDeps during a prompt turn while host
	// wake paths read it, so reads go through loopDeps under depsMu.
	Name:  "loop-admission-deps-read-through-accessor",
	Claim: "Admission.deps is written by setDeps during a prompt turn while host wake paths read it, so reads go through loopDeps under depsMu.",
	Anchors: []invariants.Anchor{
		invariants.Decl("internal/coordinator/loopwake", "Admission.deps"),
		invariants.Func("internal/coordinator/loopwake", "Admission.loopDeps"),
		invariants.Func("internal/coordinator/loopwake", "Admission.setDeps"),
	},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal/coordinator/loopwake") {
			f.Funcs(func(fn *ast.FuncDecl) {
				if invariants.ReceiverType(fn) != "Admission" || fn.Name.Name == "loopDeps" || fn.Name.Name == "setDeps" ||
					len(fn.Recv.List[0].Names) == 0 {
					return
				}
				recv := fn.Recv.List[0].Names[0].Name
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "deps" {
						if id, ok := sel.X.(*ast.Ident); ok && id.Name == recv {
							r.ReportAt(sel.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(sel.Pos())}, "%s reads %s.deps directly; snapshot through %s.loopDeps()", fn.Name.Name, recv, recv)
						}
					}
					return true
				})
			})
		}
	},
}}

var isolation = []invariants.Invariant{{
	// Isolation codes come from the outcome registry, whose policy code
	// values are generated from the catalog.
	Name:    "isolation-codes-have-one-registry",
	Claim:   "Isolation codes come from the outcome registry, whose policy code values are generated from the catalog.",
	Anchors: []invariants.Anchor{invariants.GoPath("internal/isolation/outcomes.go")},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal") {
			if f.Rel == "internal/isolation/outcomes.go" || f.Rel == "internal/policycode/codes.generated.go" || f.Rel == "internal/policycode/stock.generated.go" {
				continue
			}
			invariants.StringLits(f.Syntax(), func(lit *ast.BasicLit, value string) {
				if strings.HasPrefix(value, "SANDBOX_") || strings.HasPrefix(value, "REMOTE_PACKAGE_EXECUTION_") {
					r.ReportAt(lit.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(lit.Pos())}, "isolation code %s outside internal/isolation/outcomes.go", value)
				}
			})
		}
	},
}, {
	// Approval verdicts stay silent handling or a human ask; the control
	// plane and human rules are the only hard denies.
	Name:    "approval-plane-has-no-system-deny",
	Claim:   "Approval verdicts stay silent handling or a human ask; the control plane and human rules are the only hard denies.",
	Anchors: []invariants.Anchor{invariants.Decl("internal/gate", "Verdict"), invariants.Decl("internal/hitl", "ApprovalResult.Denied")},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/settings/rule_gate.go:deniedByRules", Reason: "a human policy rule denies"},
		{Call: "check", Finding: "violation", Key: "internal/settings/rule_gate.go:controlPlaneDenyResult", Reason: "the control plane is the one path-shaped hard deny"},
	},
	Check: func(r *invariants.Run) {
		gate := r.TypedPackage("internal/gate").Types
		verdictObj := gate.Scope().Lookup("Verdict")
		var verdictType types.Type
		if verdictObj != nil {
			verdictType = verdictObj.Type()
		}
		var verdicts []invariants.Item
		for _, name := range gate.Scope().Names() {
			if c, ok := gate.Scope().Lookup(name).(*types.Const); ok {
				if verdictType != nil && types.Identical(c.Type(), verdictType) {
					verdicts = append(verdicts, invariants.GoItem(name, c.Pos()))
				}
			}
		}
		verdictPos := r.Declaration("internal/gate", "Verdict").Node.Pos()
		wantVerdicts := []invariants.Item{
			invariants.GoItem("Ask", verdictPos),
			invariants.GoItem("Silent", verdictPos),
		}
		r.ExactCoverage("gate_verdicts",
			invariants.Side{Name: "allowed gate.Verdict constants", Items: wantVerdicts},
			invariants.Side{Name: "declared gate.Verdict constants", Items: verdicts},
		)
		for _, prog := range r.Corpus.Programs() {
			hitlPkg, ok := prog.Packages["github.com/lycaon/lycaon/internal/hitl"]
			if !ok {
				continue
			}
			approvalResult, deniedField, deniedIdx := lookupApprovalResultDenied(hitlPkg.Types)
			if approvalResult == nil || deniedField == nil {
				continue
			}
			minted := map[string]int{}
			secondPos := map[string]token.Pos{}
			for _, tp := range prog.Packages {
				for _, f := range tp.Files {
					if f.IsTest || !strings.HasPrefix(f.Rel, "internal/") {
						continue
					}
					inspectDeniedWrites(r, f, tp.Info, approvalResult, deniedField, deniedIdx, minted, secondPos)
				}
			}
			for site, n := range minted {
				if n > 1 {
					r.ReportAt(secondPos[site], invariants.ID{Call: "check", Finding: "multiple_denies", Key: site}, "%s mints %d hard denies, want one", site, n)
				}
			}
		}
	},
}}

func lookupApprovalResultDenied(hitlPkg *types.Package) (*types.Named, *types.Var, int) {
	if hitlPkg == nil {
		return nil, nil, -1
	}
	tn, ok := hitlPkg.Scope().Lookup("ApprovalResult").(*types.TypeName)
	if !ok {
		return nil, nil, -1
	}
	named, ok := types.Unalias(tn.Type()).(*types.Named)
	if !ok {
		return nil, nil, -1
	}
	st, ok := named.Underlying().(*types.Struct)
	if !ok {
		return nil, nil, -1
	}
	for i := range st.NumFields() {
		if f := st.Field(i); f.Name() == "Denied" {
			return named, f, i
		}
	}
	return nil, nil, -1
}

// inspectDeniedWrites enforces that hitl.ApprovalResult.Denied is only set
// to a non-false value at explicitly exempted hard-deny constructors.
// Boundary: checks typed composite literals (including elided-type and
// aliased literals), direct/embedded/range/multi-result field assignments,
// and address-taking (&x.Denied). General reflection or cross-function
// pointer dataflow is intentionally out of scope.
func inspectDeniedWrites(r *invariants.Run, f *invariants.GoFile, info *types.Info, approvalResult *types.Named, deniedField *types.Var, deniedIdx int, minted map[string]int, secondPos map[string]token.Pos) {
	record := func(pos token.Pos) {
		site := f.Site(pos)
		minted[site]++
		if minted[site] == 2 {
			secondPos[site] = pos
		}
		if !r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: site}) {
			r.ReportAt(pos, invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(pos)}, "ApprovalResult.Denied write outside human policy and control-plane enforcement")
		}
	}
	ast.Inspect(f.Syntax(), func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CompositeLit:
			if !isApprovalResultType(info.TypeOf(node), approvalResult) {
				return true
			}
			for i, elt := range node.Elts {
				if kv, ok := elt.(*ast.KeyValueExpr); ok {
					if key, ok := kv.Key.(*ast.Ident); ok && info.Uses[key] == deniedField && !isConstBoolFalse(info, kv.Value) {
						record(kv.Pos())
					}
				} else if i == deniedIdx && !isConstBoolFalse(info, elt) {
					record(elt.Pos())
				}
			}
		case *ast.AssignStmt:
			for i, lhs := range node.Lhs {
				if !selectsField(info, lhs, deniedField) {
					continue
				}
				if node.Tok == token.ASSIGN && len(node.Lhs) == len(node.Rhs) && isConstBoolFalse(info, node.Rhs[i]) {
					continue
				}
				record(lhs.Pos())
			}
		case *ast.RangeStmt:
			if selectsField(info, node.Key, deniedField) {
				record(node.Key.Pos())
			}
			if selectsField(info, node.Value, deniedField) {
				record(node.Value.Pos())
			}
		case *ast.UnaryExpr:
			if node.Op == token.AND && selectsField(info, node.X, deniedField) {
				record(node.Pos())
			}
		}
		return true
	})
}

func isApprovalResultType(t types.Type, target *types.Named) bool {
	if t == nil {
		return false
	}
	t = types.Unalias(t)
	if ptr, ok := t.(*types.Pointer); ok {
		t = types.Unalias(ptr.Elem())
	}
	named, ok := t.(*types.Named)
	return ok && named == target
}

func selectsField(info *types.Info, expr ast.Expr, field *types.Var) bool {
	if expr == nil {
		return false
	}
	sel, ok := ast.Unparen(expr).(*ast.SelectorExpr)
	if !ok {
		return false
	}
	if s, ok := info.Selections[sel]; ok && s.Kind() == types.FieldVal && s.Obj() == field {
		return true
	}
	return info.Uses[sel.Sel] == field
}

func isConstBoolFalse(info *types.Info, expr ast.Expr) bool {
	if expr == nil {
		return false
	}
	tv, ok := info.Types[expr]
	return ok && tv.Value != nil && tv.Value.Kind() == constant.Bool && !constant.BoolVal(tv.Value)
}

const bootRecoveryPkg = "github.com/lycaon/lycaon/internal/bootrecovery"

var bootRecovery = []invariants.Invariant{{
	// Startup recovery registers a bootrecovery.Entry: ordering and failure
	// policy belong to the registry.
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
						r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(call.Pos())}, "calls %s inline; register a bootrecovery.Entry", name)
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
	// Only admitted authorship falls back to the host's person; a decision
	// uses people.Deciding and refuses without a caller.
	Name:    "acting-fallback-only-for-admitted-authorship",
	Claim:   "Only admitted authorship falls back to the host's person; a decision uses people.Deciding and refuses without a caller.",
	Anchors: []invariants.Anchor{invariants.Func("internal/people", "Acting"), invariants.Func("internal/people", "Deciding")},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/session/store:sqlSessions.CreateWithStatus", Reason: "a root chat the host opens belongs to the host's person"},
		{Call: "check", Finding: "violation", Key: "internal/session/store:sqlSessions.CreateReserved", Reason: "a reserved root chat uses the same admitted ownership as other root chats"},
		{Call: "check", Finding: "violation", Key: "internal/session/transcript:Service.PromptAuthor", Reason: "a prompt without an admission receipt is authored by its request's caller"},
		{Call: "check", Finding: "violation", Key: "internal/session/submissions:Service.admitPrompt", Reason: "a user prompt admission names its request's caller"},
		{Call: "check", Finding: "violation", Key: "internal/editordoc:authorshipTracker.personActor", Reason: "editor transitions are authored by their client's person"},
		{Call: "check", Finding: "violation", Key: "internal/sourceledger:Store.operationPerson", Reason: "user-origin source operations without an explicit person"},
		{Call: "check", Finding: "violation", Key: "internal/projectsource:SourceMutationJournal.insertWith", Reason: "user file mutations journal their person"},
	},
	Check: func(r *invariants.Run) {
		acting := invariants.Identity{Pkg: "github.com/lycaon/lycaon/internal/people", Name: "Acting"}
		for _, f := range r.GoFiles(invariants.Production, invariants.Source...) {
			if invariants.Under(f, "internal/people") {
				continue
			}
			f.Funcs(func(fn *ast.FuncDecl) {
				calls := false
				r.RefsTo(f, fn.Body, func(invariants.Reference) {
					calls = true
				}, acting)
				if key := f.Dir + ":" + invariants.FuncName(fn); calls && !r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: key}) {
					r.ReportAt(fn.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: key}, "%s: people.Acting credits the host's person outside admitted authorship", key)
				}
			})
		}
	},
}, {
	// State-changing routes register through registerV1Operation, which
	// records the person action.
	Name:  "state-changing-routes-record-the-person-action",
	Claim: "State-changing routes register through registerV1Operation, which records the person action.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/api", "Server.registerV1Operation"),
		invariants.Func("internal/api", "registerRootOperation"),
	},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/api/harness_control.go", Reason: "harness control plane for driven test stacks"},
		{Call: "check", Finding: "violation", Key: "internal/api/harness_preparation.go", Reason: "harness control plane for driven test stacks"},
	},
	Check: func(r *invariants.Run) {
		if !callsMethod(r.FuncDecl("internal/api", "Server.registerV1Operation").Body, "recordPersonAction") {
			r.Report(invariants.ID{Call: "check", Finding: "violation"}, "registerV1Operation must wrap every handler with recordPersonAction")
		}
		for _, f := range r.GoFiles(invariants.Production, "internal/api") {
			if f.Dir != "internal/api" {
				continue
			}
			f.Funcs(func(fn *ast.FuncDecl) {
				if fn.Name.Name == "registerV1Operation" || fn.Name.Name == "registerRootOperation" ||
					!registersStateChangingRoute(fn.Body) || r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: f.Rel}) {
					return
				}
				r.ReportAt(fn.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Rel}, "%s:%s registers a state-changing route outside registerV1Operation", f.Rel, fn.Name.Name)
			})
		}
	},
}, {
	// Unauthenticated root operations bypass caller binding, so they read.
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
							methods[value.Names[0].Name], _ = invariants.LiteralString(kv.Value)
						}
					}
				}
				return true
			})
		}
		r.Expect(len(methods), "generated operations")
		registerRoot := invariants.Identity{Pkg: "github.com/lycaon/lycaon/internal/api", Name: "registerRootOperation"}
		for _, f := range files {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				if ref.Use != invariants.RefCall {
					r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(ref.Pos)}, "registerRootOperation used as a value; its arguments cannot be checked")
					return
				}
				call := ref.Node.(*ast.CallExpr)
				if len(call.Args) < 2 {
					return
				}
				op, ok := call.Args[1].(*ast.Ident)
				if !ok {
					r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(call.Pos())}, "registerRootOperation takes a generated operation variable")
				} else if methods[op.Name] != "GET" {
					r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(call.Pos())}, "%s is %q; root operations must be reads", op.Name, methods[op.Name])
				}
			}, registerRoot)
		}
	},
}}

// callsMethod reports a call to any receiver's method name below body.
func callsMethod(body ast.Node, name string) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == name {
				found = true
			}
		}
		return !found
	})
	return found
}

// registersStateChangingRoute finds a router registration of a literal
// route with a state-changing method, or a non-GET Method registration.
func registersStateChangingRoute(body ast.Node) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || found {
			return !found
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || len(call.Args) < 2 {
			return true
		}
		first, _ := invariants.LiteralString(call.Args[0])
		switch sel.Sel.Name {
		case "Post", "Put", "Patch", "Delete":
			found = strings.HasPrefix(first, "/")
		case "Method", "MethodFunc":
			found = !strings.EqualFold(first, "GET")
		}
		return !found
	})
	return found
}
