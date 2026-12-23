package forbiddencalls

import (
	"go/ast"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var groundingEscalation = []invariants.Invariant{{
	// Reads of blocking escalation state (IsEscalated) are permitted only on
	// mode-aware paths, and AmbientGroundingCoordinator.IsEscalated itself
	// must guard on EscalateMode so advisory modes (warn/flag) never refuse.
	Name:  "blocking-escalation-reads-are-mode-aware",
	Claim: "Blocking escalation reads respect mode so advisory modes do not block.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/grounding", "StateStore.IsEscalated"),
		invariants.Func("internal/coordinator/grounding", "AmbientGroundingCoordinator.IsEscalated"),
	},
	Exempt: []invariants.Exemption{
		{Key: "internal/coordinator/grounding/ambient.go", Reason: "combines local and ambient state after checking blocking mode"},
		{Key: "internal/coordinator/loopwake/admission.go", Reason: "uses the injected mode-aware escalation predicate before admission"},
		{Key: "internal/session/promptsource/loop.go", Reason: "delegates prompt admission to the mode-aware grounding coordinator"},
		{Key: "internal/session/turnexecution/run.go", Reason: "checks the mode-aware grounding coordinator before starting a turn"},
		{Key: "internal/toolhost/grounding_service.go", Reason: "tests the blocking mode alongside state before refusing the tool"},
	},
	Check: func(r *invariants.Run) {
		ambientFn := r.FuncDecl("internal/coordinator/grounding", "AmbientGroundingCoordinator.IsEscalated")
		checksMode := false
		ast.Inspect(ambientFn.Body, func(n ast.Node) bool {
			// CircuitBreakerConfig.Blocks is the typed read of EscalateMode.
			if sel, ok := n.(*ast.SelectorExpr); ok && (sel.Sel.Name == "EscalateMode" || sel.Sel.Name == "Blocks") {
				checksMode = true
				return false
			}
			return true
		})
		if !checksMode {
			r.ReportAt(ambientFn.Pos(), "AmbientGroundingCoordinator.IsEscalated", "AmbientGroundingCoordinator.IsEscalated does not check EscalateMode; advisory modes (warn/flag) must never refuse")
		}

		calls := 0
		for _, f := range r.GoFiles(invariants.Production, invariants.Source...) {
			// IsEscalated is invoked through local interfaces and a function-typed
			// dependency field as well as concrete types, so match by callee name.
			invariants.CallExprs(f.Syntax(), func(call *ast.CallExpr) {
				if invariants.CalleeName(call) != "IsEscalated" {
					return
				}
				calls++
				r.ReportAt(call.Pos(), f.Rel, "IsEscalated called outside registered mode-aware paths; register a mode-aware guard in GB10 I5")
			})
		}
		r.Expect(calls, "calls to IsEscalated")
	},
}}
