package forbiddencalls

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const anchorPkg = "github.com/lycaon/lycaon/internal/coordinator/anchor"

var coordinator = []invariants.Invariant{{
	// A match context carries a workflow only through anchor.RunMatch, which
	// binds the workflow version.
	Name:    "match-context-workflow-through-run-match",
	Claim:   "A match context carries a workflow only through anchor.RunMatch, which binds the workflow version.",
	Anchors: []invariants.Anchor{invariants.Decl("internal/coordinator/anchor", "MatchContext.Workflow"), invariants.Func("internal/coordinator/anchor", "RunMatch")},
	Exempt:  []invariants.Exemption{{Call: "check", Finding: "violation", Key: "internal/coordinator/anchor/binding.go:RunMatch", Reason: "the binding constructor itself"}},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal") {
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				lit, ok := n.(*ast.CompositeLit)
				if !ok || !isMatchContext(r, f, lit.Type) || !setsField(lit, "Workflow") || r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: f.Site(lit.Pos())}) {
					return true
				}
				r.ReportAt(lit.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(lit.Pos())}, "builds MatchContext{Workflow: ...}; use anchor.RunMatch to bind the workflow version")
				return true
			})
		}
	},
}}

func isMatchContext(r *invariants.Run, f *invariants.GoFile, typ ast.Expr) bool {
	if id, ok := typ.(*ast.Ident); ok {
		return id.Name == "MatchContext" && f.Pkg == anchorPkg
	}
	if invariants.TypeName(typ) != "MatchContext" {
		return false
	}
	id, ok := r.Qualified(f, typ)
	return ok && id.Is(anchorPkg, "MatchContext")
}

// setsField reports a keyed composite literal element for field.
func setsField(lit *ast.CompositeLit, field string) bool {
	for _, elt := range lit.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			if key, ok := kv.Key.(*ast.Ident); ok && key.Name == field {
				return true
			}
		}
	}
	return false
}

var transcriptPublish = []invariants.Invariant{{
	// AppendMessages stamps ord and seq onto its variadic slice; publishing
	// the pre-stamp value would pin the card at the top of the transcript.
	Name:    "publish-message-append-uses-the-stamped-copy",
	Claim:   "AppendMessages stamps ord and seq onto its variadic slice; publishing the pre-stamp value would pin the card at the top of the transcript.",
	Anchors: []invariants.Anchor{invariants.Func("internal/events", "Publisher.PublishMessageAppend"), invariants.Func("internal/session/store", "sqlTranscript.AppendMessages")},
	Check: func(r *invariants.Run) {
		publishAppend := invariants.Identity{
			Pkg:  "github.com/lycaon/lycaon/internal/events",
			Recv: "Publisher",
			Name: "PublishMessageAppend",
		}
		for _, f := range r.GoFiles(invariants.Production, "internal") {
			f.Funcs(func(fn *ast.FuncDecl) {
				copied := map[string]bool{}
				invariants.CallExprs(fn.Body, func(call *ast.CallExpr) {
					// AppendMessages is called through several local interfaces and a
					// function-typed struct field, so matching by name keeps the net
					// wide while PublishMessageAppend is resolved by identity.
					if invariants.CalleeName(call) == "AppendMessages" {
						if len(call.Args) >= 3 && !call.Ellipsis.IsValid() {
							if id, ok := call.Args[len(call.Args)-1].(*ast.Ident); ok {
								copied[id.Name] = true
							}
						}
						return
					}
					if invariants.CalleeName(call) == "PublishMessageAppend" {
						if res := r.ResolveCall(f, call); res.IsResolved() && res.Object == publishAppend {
							if len(call.Args) < 4 {
								return
							}
							if id, ok := call.Args[len(call.Args)-1].(*ast.Ident); ok && copied[id.Name] {
								r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(call.Pos())}, "publishes %s after appending it by value; publish the stamped slice element", id.Name)
							}
						}
					}
				})
			})
		}
	},
}}

var coordinatorWaits = []invariants.Invariant{{
	// Every armed sleep names who ends it and why it holds.
	Name:    "enter-sleep-names-its-mover-and-hold",
	Claim:   "Every armed sleep names who ends it and why it holds.",
	Anchors: []invariants.Anchor{invariants.Func("internal/coordinator/loopwake", "Waits.EnterSleep"), invariants.Decl("internal/coordinator/loopwake", "SleepMoverHost"), invariants.Decl("internal/coordinator/loopwake", "SleepHoldNone")},
	Check: func(r *invariants.Run) {
		enterSleep := invariants.Identity{
			Pkg:  loopwakePkg,
			Recv: "Waits",
			Name: "EnterSleep",
		}
		calls := 0
		for _, pkg := range r.TypedPackages(invariants.Source...) {
			syntax := pkg.Syntax()
			for i, f := range pkg.Files {
				r.RefsTo(f, syntax[i], func(ref invariants.Reference) {
					if ref.Use != invariants.RefCall {
						r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(ref.Pos)}, "EnterSleep used as a value; its arguments cannot be checked")
						return
					}
					call := ref.Node.(*ast.CallExpr)
					calls++
					if len(call.Args) != 8 {
						r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(call.Pos())}, "EnterSleep takes a mover and a hold kind; this call passes %d arguments", len(call.Args))
						return
					}
					if !namedLoopwakeConstant(pkg, call.Args[6], "SleepMover") {
						r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(call.Pos())}, "mover %s is not a named SleepMover constant", exprString(call.Args[6]))
					}
					if !namedLoopwakeConstant(pkg, call.Args[7], "SleepHoldKind") {
						r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(call.Pos())}, "hold kind %s is not a named SleepHoldKind constant", exprString(call.Args[7]))
					}
				}, enterSleep)
			}
		}
		r.Expect(calls, "EnterSleep calls")
	},
}, {
	// The sleep deadline moves only where the lease moves with it.
	Name:    "sleep-deadline-writes-stay-in-the-lease-funnel",
	Claim:   "The sleep deadline moves only where the lease moves with it.",
	Anchors: []invariants.Anchor{invariants.Package("internal/coordinator/loopwake")},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "enterSleep", Reason: "arms the sleep and opens its lease"},
		{Call: "check", Finding: "violation", Key: "breakSleep", Reason: "ends the sleep and closes its lease"},
		{Call: "check", Finding: "violation", Key: "DisarmTimerBackstop", Reason: "disarms the backstop and moves the lease with it"},
	},
	Check: func(r *invariants.Run) {
		pkg := r.TypedPackage("internal/coordinator/loopwake")
		for _, file := range pkg.Syntax() {
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					assign, ok := n.(*ast.AssignStmt)
					if !ok {
						return true
					}
					for _, lhs := range assign.Lhs {
						if sel, ok := lhs.(*ast.SelectorExpr); ok && sel.Sel.Name == "until" && isSleepState(pkg.Info.Selections[sel]) &&
							!r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: fn.Name.Name}) {
							r.ReportAt(assign.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(assign.Pos())}, "%s writes the sleep deadline outside the lease funnel", fn.Name.Name)
						}
					}
					return true
				})
			}
		}
	},
}}

const loopwakePkg = "github.com/lycaon/lycaon/internal/coordinator/loopwake"

// namedLoopwakeConstant reports an argument that names a loopwake constant of
// the given type other than its zero value, which reads as no mover or no hold.
func namedLoopwakeConstant(pkg *invariants.TypedPackage, arg ast.Expr, typeName string) bool {
	var id *ast.Ident
	switch e := ast.Unparen(arg).(type) {
	case *ast.Ident:
		id = e
	case *ast.SelectorExpr:
		id = e.Sel
	}
	if id == nil {
		return false
	}
	c, ok := pkg.Info.Uses[id].(*types.Const)
	if !ok || c.Pkg() == nil || c.Pkg().Path() != loopwakePkg {
		return false
	}
	named, ok := c.Type().(*types.Named)
	return ok && named.Obj().Name() == typeName && named.Obj().Pkg() == c.Pkg() &&
		c.Val().Kind() == constant.String && constant.StringVal(c.Val()) != ""
}

// isSleepState reports a field selection on the per-session sleep state,
// the struct that holds both until and armed.
func isSleepState(sel *types.Selection) bool {
	if sel == nil || sel.Kind() != types.FieldVal {
		return false
	}
	recv := sel.Recv()
	if ptr, ok := recv.(*types.Pointer); ok {
		recv = ptr.Elem()
	}
	st, ok := recv.Underlying().(*types.Struct)
	if !ok {
		return false
	}
	for i := range st.NumFields() {
		if st.Field(i).Name() == "armed" {
			return true
		}
	}
	return false
}

// runtimeEngineFields hold engines whose methods re-enter Runtime through
// session-manager callbacks.
var runtimeEngineFields = []string{"assembler", "kicks", "board", "loop"}

var runtimeLock = []invariants.Invariant{{
	// Runtime methods snapshot an engine field under depsMu and call it after
	// Unlock: an engine call re-enters Runtime and would deadlock.
	Name:    "runtime-methods-release-deps-mu-before-engine-calls",
	Claim:   "Runtime methods snapshot an engine field under depsMu and call it after Unlock: an engine call re-enters Runtime and would deadlock.",
	Anchors: runtimeLockAnchors(),
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(func(f *invariants.GoFile) bool { return !f.IsTest && f.Dir == "internal/coordinator" }, "internal/coordinator") {
			f.Funcs(func(fn *ast.FuncDecl) {
				if fn.Recv == nil {
					return
				}
				if star, ok := fn.Recv.List[0].Type.(*ast.StarExpr); !ok || invariants.TypeName(star) != "Runtime" {
					return
				}
				for _, pos := range lockedEngineCalls(fn) {
					r.ReportAt(pos, invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(pos)}, "%s calls an engine while r.depsMu is held; snapshot, Unlock, then call", fn.Name.Name)
				}
			})
		}
	},
}}

func runtimeLockAnchors() []invariants.Anchor {
	out := []invariants.Anchor{invariants.Decl("internal/coordinator", "Runtime.depsMu")}
	for _, field := range runtimeEngineFields {
		out = append(out, invariants.Decl("internal/coordinator", "Runtime."+field))
	}
	return out
}

// lockedEngineCalls returns r.<engine>.Method(...) calls made between
// r.depsMu.Lock() and the next Unlock, or anywhere after a deferred Unlock.
func lockedEngineCalls(fn *ast.FuncDecl) []token.Pos {
	var out []token.Pos
	locked, deferUnlock := false, false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CallExpr:
			sel, ok := node.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			switch exprString(sel) {
			case "r.depsMu.Lock":
				locked = true
				return true
			case "r.depsMu.Unlock":
				locked = locked && deferUnlock
				return true
			}
			if inner, ok := sel.X.(*ast.SelectorExpr); ok && locked && exprString(inner.X) == "r" && contains(runtimeEngineFields, inner.Sel.Name) {
				out = append(out, node.Pos())
			}
		case *ast.DeferStmt:
			deferUnlock = deferUnlock || exprString(node.Call.Fun) == "r.depsMu.Unlock"
		}
		return true
	})
	return out
}
