package forbiddencalls

import (
	"go/ast"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// modeAwareEscalationReaders are the production files that consume
// IsEscalated on a mode-aware path (either gating directly on
// CircuitBreaker.EscalateMode == "block" or reading through
// AmbientGroundingCoordinator.IsEscalated, which enforces EscalateMode).
var modeAwareEscalationReaders = map[string]bool{
	"internal/coordinator/grounding/ambient.go":  true,
	"internal/coordinator/loopwake/admission.go": true,
	"internal/session/promptsource/loop.go":      true,
	"internal/session/turnexecution/run.go":      true,
	"internal/toolhost/grounding_service.go":     true,
}

var groundingEscalation = []invariants.Invariant{{
	// Reads of blocking escalation state (IsEscalated) are permitted only on
	// mode-aware paths, and AmbientGroundingCoordinator.IsEscalated itself
	// must guard on EscalateMode so advisory modes (warn/flag) never refuse.
	Name:  "blocking-escalation-reads-are-mode-aware",
	Claim: "Reads of blocking escalation state (IsEscalated) are permitted only on mode-aware paths, and AmbientGroundingCoordinator.IsEscalated itself must guard on EscalateMode so advisory modes (warn/flag) never refuse.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/grounding", "StateStore.IsEscalated"),
		invariants.Func("internal/coordinator/grounding", "AmbientGroundingCoordinator.IsEscalated"),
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
			r.ReportAt(ambientFn.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(ambientFn.Pos())}, "AmbientGroundingCoordinator.IsEscalated does not check EscalateMode; advisory modes (warn/flag) must never refuse")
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
				if modeAwareEscalationReaders[f.Rel] || r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: f.Rel}) {
					return
				}
				r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(call.Pos())}, "IsEscalated called outside registered mode-aware paths; register a mode-aware guard in GB10 I5")
			})
		}
		r.Expect(calls, "calls to IsEscalated")
	},
}}
