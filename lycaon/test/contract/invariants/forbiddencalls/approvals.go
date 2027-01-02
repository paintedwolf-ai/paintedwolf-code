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
		{Call: "check", Finding: "violation", Key: "internal/hitl/approval_plan.go:NewApprovalPlanWithPathSubjects", Reason: "plan construction"},
		{Call: "check", Finding: "violation", Key: "internal/hitl/checkpoint_wire.go:wireApprovalPlan", Reason: "checkpoint wire projection"},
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
				if at != nil {
					r.ReportAt(at.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(at.Pos())}, "writes RecommendedOptionID outside approval plan construction")
				}
				return true
			})
		}
	},
}, {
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
					r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(call.Pos())}, "gate.Posture(...) conversion carries an unchecked token; use gate.ParsePosture")
				}
			})
		}
	},
}, {
	// The rule reads literals under internal that name their type and their
	// fields. It does not see one in a list that leaves the type out, a scope
	// that is filled after its literal, nor whether the folder is empty.
	Name:    "an-action-names-its-project-with-the-folder",
	Claim:   "A project's rules are read from its folder, so an action that names its project names the folder too; without it the action is judged as if the project had no rules.",
	Anchors: []invariants.Anchor{invariants.Decl("internal/hitl", "ActionScope.ProjectID"), invariants.Decl("internal/hitl", "ActionScope.ProjectDir")},
	Check: func(r *invariants.Run) {
		reportFieldWithoutItsPair(r, fieldPair{
			dir: "internal/hitl", typeName: "ActionScope", with: "ProjectID", needs: "ProjectDir",
			message: "names a project without its folder, so the project's own rules do not count; a tool call takes its scope from ToolContext.ApprovalScope",
		})
	},
}}

// fieldPair is a field of a struct that says less than it seems to without another.
type fieldPair struct{ dir, typeName, with, needs, message string }

// reportFieldWithoutItsPair reports literals that name pair.with and leave out
// pair.needs. It sees literals that name their type and their fields.
func reportFieldWithoutItsPair(r *invariants.Run, pair fieldPair) {
	for _, f := range r.GoFiles(invariants.Production, "internal") {
		ast.Inspect(f.Syntax(), func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok || lit.Type == nil || invariants.TypeName(lit.Type) != pair.typeName {
				return true
			}
			if _, local := lit.Type.(*ast.Ident); !local || !invariants.Under(f, pair.dir) {
				if id, ok := r.Qualified(f, lit.Type); !ok || !id.Is("github.com/lycaon/lycaon/"+pair.dir, pair.typeName) {
					return true
				}
			}
			named := map[string]bool{}
			for _, element := range lit.Elts {
				if field, ok := element.(*ast.KeyValueExpr); ok {
					if key, ok := field.Key.(*ast.Ident); ok {
						named[key.Name] = true
					}
				}
			}
			if named[pair.with] && !named[pair.needs] {
				r.ReportAt(lit.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(lit.Pos())}, "%s", pair.message)
			}
			return true
		})
	}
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
		{Call: "check", Finding: "violation", Key: "internal/coordinator/loopwake/admission.go:(*Admission).loopDeps", Reason: "reads under depsMu"},
		{Call: "check", Finding: "violation", Key: "internal/coordinator/loopwake/admission.go:(*Admission).setDeps", Reason: "writes under depsMu"},
	},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal/coordinator/loopwake") {
			f.Funcs(func(fn *ast.FuncDecl) {
				if invariants.ReceiverType(fn) != "Admission" || len(fn.Recv.List[0].Names) == 0 {
					return
				}
				recv := fn.Recv.List[0].Names[0].Name
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "deps" {
						if id, ok := sel.X.(*ast.Ident); ok && id.Name == recv {
							r.ReportAt(sel.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(sel.Pos())}, "%s reads %s.deps directly; snapshot through %s.loopDeps()", fn.Name.Name, recv, recv)
						}
					}
					return true
				})
			})
		}
	},
}}

var isolation = []invariants.Invariant{{
	Name:    "isolation-codes-have-one-registry",
	Claim:   "Isolation codes come from the outcome registry's constants.",
	Anchors: []invariants.Anchor{invariants.GoPath("internal/isolation/outcomes.go")},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/policycode/codes.generated.go", Reason: "generated from the catalog and supplies the registry's code values"},
		{Call: "check", Finding: "violation", Key: "internal/policycode/stock.generated.go", Reason: "generated from the catalog and lists every stock code"},
	},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal") {
			invariants.StringLits(f.Syntax(), func(lit *ast.BasicLit, value string) {
				if strings.HasPrefix(value, "SANDBOX_") || strings.HasPrefix(value, "REMOTE_PACKAGE_EXECUTION_") {
					r.ReportAt(lit.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Rel}, "isolation code %s outside internal/isolation/outcomes.go", value)
				}
			})
		}
	},
}, {
	Name:    "approval-plane-has-no-system-deny",
	Claim:   "Approval verdicts stay silent handling or a human ask; the control plane and human rules are the only hard denies.",
	Anchors: []invariants.Anchor{invariants.Decl("internal/gate", "Verdict"), invariants.Decl("internal/hitl", "ApprovalResult.Denied")},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/settings/rule_gate.go:deniedByRules", Reason: "a human policy rule denies"},
		{Call: "check", Finding: "violation", Key: "internal/settings/rule_gate.go:controlPlaneDenyResult", Reason: "the control plane is the one path-shaped hard deny"},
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
		r.ExactCoverage("agree_1", snib.Side{Name: "allowed verdicts", Items: invariants.ValuesAt(r.Declaration("internal/gate", "Verdict").Pos, []string{"Ask", "Silent"})},
			snib.Side{Name: "gate.Verdict constants", Items: verdicts},
		)
		minted := map[string]bool{}
		reportDeny := func(f *invariants.GoFile, pos token.Pos) {
			site := f.Site(pos)
			if minted[site] {
				r.ReportAt(pos, invariants.ID{Call: "check", Finding: "violation", Key: site + ":duplicate"}, "more than one hard deny")
			}
			minted[site] = true
			r.ReportAt(pos, invariants.ID{Call: "check", Finding: "violation", Key: site}, "ApprovalResult{Denied: true} outside human policy and control-plane enforcement")
		}
		for _, pkg := range r.TypedPackages("internal") {
			syntax := pkg.Syntax()
			for i, f := range pkg.Files {
				ast.Inspect(syntax[i], func(n ast.Node) bool {
					switch node := n.(type) {
					case *ast.CompositeLit:
						if isModuleType(pkg.Info.TypeOf(node), "internal/hitl", "ApprovalResult") && trueField(pkg.Info, node, "Denied") {
							reportDeny(f, node.Pos())
						}
					case *ast.AssignStmt:
						for idx, lhs := range node.Lhs {
							sel, ok := ast.Unparen(lhs).(*ast.SelectorExpr)
							if !ok || sel.Sel.Name != "Denied" || idx >= len(node.Rhs) {
								continue
							}
							s := pkg.Info.Selections[sel]
							if s != nil && isModuleType(s.Recv(), "internal/hitl", "ApprovalResult") && isConstTrue(pkg.Info, node.Rhs[idx]) {
								reportDeny(f, node.Pos())
							}
						}
					}
					return true
				})
			}
		}
	},
}}

func isConstTrue(info *types.Info, expr ast.Expr) bool {
	if tv, ok := info.Types[expr]; ok && tv.Value != nil && tv.Value.Kind() == constant.Bool {
		return constant.BoolVal(tv.Value)
	}
	id, ok := ast.Unparen(expr).(*ast.Ident)
	return ok && id.Name == "true"
}

// trueField reports a composite literal setting field to true (including constant-folded booleans).
func trueField(info *types.Info, lit *ast.CompositeLit, field string) bool {
	for _, elt := range lit.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			if key, ok := kv.Key.(*ast.Ident); ok && key.Name == field {
				return isConstTrue(info, kv.Value)
			}
		}
	}
	return false
}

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
						r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(call.Pos())}, "calls %s inline; register a bootrecovery.Entry", name)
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
			f.Funcs(func(fn *ast.FuncDecl) {
				key := f.Dir + ":" + invariants.FuncName(fn)
				r.RefsTo(f, fn.Body, func(ref invariants.Reference) {
					r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: key}, "people.Acting credits the host's person outside admitted authorship")
				}, acting)
			})
		}
	},
}, {
	Name:  "state-changing-routes-record-the-person-action",
	Claim: "State-changing routes register through registerV1Operation, which records the person action.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/api", "Server.registerV1Operation"),
		invariants.Func("internal/api", "registerRootOperation"),
	},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/api/harness_control.go:(*HarnessControl).registerHarnessRoutes", Reason: "harness control plane for driven test stacks"},
		{Call: "check", Finding: "violation", Key: "internal/api/harness_preparation.go:(*HarnessPreparation).registerHarnessPreparation", Reason: "harness preparation for driven test stacks"},
		{Call: "check", Finding: "violation", Key: "internal/api/routes.go:(*Server).registerV1Operation", Reason: "records the person action before dispatch"},
		{Call: "check", Finding: "violation", Key: "internal/api/routes.go:registerRootOperation", Reason: "root-operations-are-reads checks the method of each supplied operation"},
	},
	Check: func(r *invariants.Run) {
		decl := r.Declaration("internal/api", "Server.registerV1Operation")
		fn := r.FuncDecl("internal/api", "Server.registerV1Operation")
		records := false
		r.CallsTo(decl.File, fn.Body, invariants.AcceptUse("only a call establishes recording"), func(*ast.CallExpr, invariants.Identity) {
			records = true
		}, invariants.Identity{Pkg: "github.com/lycaon/lycaon/internal/api", Recv: "Server", Name: "recordPersonAction"})
		if !records {
			r.ReportAt(fn.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: decl.File.Site(fn.Pos()) + ":record"}, "registerV1Operation must wrap every handler with recordPersonAction")
		}
		for _, f := range r.GoFiles(invariants.Production, "internal/api") {
			if f.Dir != "internal/api" {
				continue
			}
			invariants.CallExprs(f.Syntax(), func(call *ast.CallExpr) {
				if registersStateChangingRoute(r, f, call) {
					r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(call.Pos())}, "registers a state-changing route outside registerV1Operation")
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
					r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(call.Pos())}, "registerRootOperation takes a generated operation variable")
				} else if methods[op.Name] != "GET" {
					r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(call.Pos())}, "%s is %q; root operations must be reads", op.Name, methods[op.Name])
				}
			}, registerRoot)
		}
	},
}}

// A non-GET or unknown method may change state. Check the receiver first:
// a store's Put or Delete is not a route registration.
func registersStateChangingRoute(r *invariants.Run, f *invariants.GoFile, call *ast.CallExpr) bool {
	name := invariants.CalleeName(call)
	if !contains([]string{"Post", "Put", "Patch", "Delete", "Method", "MethodFunc"}, name) {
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
