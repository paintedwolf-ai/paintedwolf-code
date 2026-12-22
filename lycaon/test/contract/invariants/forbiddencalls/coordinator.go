package forbiddencalls

import (
	"go/ast"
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
	Exempt:  []invariants.Exemption{{Key: "internal/coordinator/anchor/binding.go:RunMatch", Reason: "the binding constructor itself"}},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal") {
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				lit, ok := n.(*ast.CompositeLit)
				if !ok || !isMatchContext(r, f, lit.Type) || !setsField(lit, "Workflow") {
					return true
				}
				r.ReportAt(lit.Pos(), f.Site(lit.Pos()), "builds MatchContext{Workflow: ...}; use anchor.RunMatch to bind the workflow version")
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
	Claim:   "AppendMessages stamps ord and seq onto its variadic slice, publishing the pre-stamp value would pin the card at the top of the transcript.",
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
								r.ReportAt(call.Pos(), f.Site(call.Pos()), "publishes %s after appending it by value; publish the stamped slice element", id.Name)
							}
						}
					}
				})
			})
		}
	},
}}

// sleepMovers are the arguments that may name who ends a sleep. A defaulted
// SleepMover reads as "not the host" and would publish no lease.
var sleepMovers = []string{
	"SleepMoverHost", "SleepMoverUser", "loopwake.SleepMoverHost", "loopwake.SleepMoverUser",
	// A re-arm carries forward the mover of the wait it continues.
	"l.activeSleepMover",
}

var coordinatorWaits = []invariants.Invariant{{
	// Every armed sleep names who ends it.
	Name:    "enter-sleep-names-its-mover",
	Claim:   "Every armed sleep names who ends it.",
	Anchors: []invariants.Anchor{invariants.Func("internal/coordinator/loopwake", "Waits.EnterSleep"), invariants.Decl("internal/coordinator/loopwake", "SleepMoverHost")},
	Check: func(r *invariants.Run) {
		enterSleep := invariants.Identity{
			Pkg:  "github.com/lycaon/lycaon/internal/coordinator/loopwake",
			Recv: "Waits",
			Name: "EnterSleep",
		}
		calls := 0
		for _, f := range r.GoFiles(invariants.Production, "internal", "cmd", "pkg", "config", "test") {
			r.CallsTo(f, f.Syntax(), invariants.ReportUse("EnterSleep used as a value, its arguments cannot be checked"), func(call *ast.CallExpr, _ invariants.Identity) {
				calls++
				if len(call.Args) != 7 {
					r.ReportAt(call.Pos(), f.Site(call.Pos()), "EnterSleep takes a mover; this call passes %d arguments", len(call.Args))
					return
				}
				mover := call.Args[6]
				if inner, ok := mover.(*ast.CallExpr); ok {
					mover = inner.Fun
				}
				if text := exprString(mover); !contains(sleepMovers, text) {
					r.ReportAt(call.Pos(), f.Site(call.Pos()), "mover %s is not a SleepMover constant", text)
				}
			}, enterSleep)
		}
		r.Expect(calls, "EnterSleep calls")
	},
}, {
	// The sleep deadline moves only where the lease moves with it.
	Name:    "sleep-deadline-writes-stay-in-the-lease-funnel",
	Claim:   "The sleep deadline moves only where the lease moves with it.",
	Anchors: []invariants.Anchor{invariants.Package("internal/coordinator/loopwake")},
	Exempt: []invariants.Exemption{
		{Key: "internal/coordinator/loopwake/wait_timer.go:enterSleep", Reason: "arms the sleep and opens its lease"},
		{Key: "internal/coordinator/loopwake/wait_lifecycle.go:breakSleep", Reason: "ends the sleep and closes its lease"},
		{Key: "internal/coordinator/loopwake/wait_lifecycle.go:DisarmTimerBackstop", Reason: "disarms the backstop and moves the lease with it"},
	},
	Check: func(r *invariants.Run) {
		pkg := r.TypedPackage("internal/coordinator/loopwake")
		for i, file := range pkg.Syntax() {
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
						if sel, ok := lhs.(*ast.SelectorExpr); ok && sel.Sel.Name == "until" && isSleepState(pkg.Info.Selections[sel]) {
							r.ReportAt(assign.Pos(), pkg.Files[i].Site(assign.Pos()), "%s writes the sleep deadline outside the lease funnel", fn.Name.Name)
						}
					}
					return true
				})
			}
		}
	},
}}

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
					r.ReportAt(pos, f.Site(pos), "%s calls an engine while r.depsMu is held; snapshot, Unlock, then call", fn.Name.Name)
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
