package forbiddencalls

import (
	"go/ast"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var toolOutput = []invariants.Invariant{{
	Name:    "model-context-json-uses-literaljson",
	Claim:   "JSON that can reach model context keeps HTML-unsafe characters literal, through literaljson.Marshal.",
	Anchors: []invariants.Anchor{invariants.Func("pkg/literaljson", "Marshal")},
	Exempt:  literalJSONExempt,
	Check: func(r *invariants.Run) {
		dirs := []string{"internal/tools/native", "internal/scan", "internal/repomap", "internal/git", "internal/webresearch",
			"internal/coordinator/loopwake", "internal/tooloutput", "internal/browser", "internal/worker", "internal/session/workercompletion"}
		jsonTargets := []invariants.Identity{
			{Pkg: "encoding/json", Name: "Marshal"},
			{Pkg: "encoding/json", Name: "MarshalIndent"},
			{Pkg: "encoding/json", Name: "NewEncoder"},
		}
		for _, f := range r.GoFiles(invariants.Production, dirs...) {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Rel}, "json.%s on a path to model context; use literaljson.Marshal", ref.Object.Name)
			}, jsonTargets...)
		}
	},
}, {
	Name:    "no-content-substring-tool-routing",
	Claim:   "Tool results echo repository bytes, so compaction routes by tool identity, never by a marker the output may quote.",
	Anchors: []invariants.Anchor{invariants.Package("internal/llm/compaction")},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/llm/compaction/chunk_compactor.go:(*ChunkCompactor).strategyFor:Contains", Reason: "reads the banner of an earlier compaction, after tool results have taken their own route"},
		{Call: "check", Finding: "violation", Key: "internal/llm/compaction/tool_compaction_banner.go:withoutPriorCompactionBanner:Index", Reason: "removes a banner before the JSON body and selects no route"},
	},
	Check: func(r *invariants.Run) {
		var searches []invariants.Identity
		for _, name := range []string{"Contains", "Index", "LastIndex", "HasPrefix", "HasSuffix", "Cut", "CutPrefix", "CutSuffix"} {
			searches = append(searches, invariants.Identity{Pkg: "strings", Name: name})
		}
		for _, f := range r.GoFiles(invariants.Production, "internal/llm/compaction") {
			r.CallsTo(f, f.Syntax(), invariants.AcceptUse("a matcher value contains no routing marker"), func(call *ast.CallExpr, id invariants.Identity) {
				if _, constant := invariants.PolicyCodeID(r, f, r.Argument(call, 1)); constant {
					r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(call.Pos()) + ":" + id.Name}, "strings.%s looks for a fixed marker in content; route by tool identity", id.Name)
				}
			}, searches...)
		}
	},
}, {
	Name:    "tool-visuals-attach-only-in-promptloop",
	Claim:   "Tool visuals attach in one place, promptloop, through AttachToolResult, whose returned content the tool result carries.",
	Anchors: []invariants.Anchor{invariants.Func("internal/visual", "AttachToolResult")},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/coordinator/promptloop/tool_result_message.go", Reason: "the one tool-result path that attaches visuals"},
		{Call: "check", Finding: "violation", Key: "internal/visual/sidecar.go:AttachToolResult", Reason: "stamps the tool call when attaching the result"},
		{Call: "check", Finding: "violation", Key: "internal/visual/store.go:LiveToolRecordingMeta", Reason: "uses the invocation ID supplied by the caller for a live recording preview"},
		{Call: "check", Finding: "violation", Key: "internal/visual/store.go:prepareEntry", Reason: "preserves the existing tool call ID from entry.Meta while validating the stored bytes"},
		{Call: "check", Finding: "violation", Key: "internal/visual/storage_state.go:metaFromRecord", Reason: "restores the stamp from persisted metadata"},
	},
	Check: func(r *invariants.Run) {
		producers := 0
		for _, f := range r.GoFiles(invariants.Production, "internal") {
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.AssignStmt:
					for i, lhs := range node.Lhs {
						if i < len(node.Rhs) && isOutVisualSelector(lhs) && assignsVisualCapture(node.Rhs[i]) {
							producers++
						}
					}
					for _, rhs := range node.Rhs {
						if isAttachToolResultCall(rhs) {
							r.ReportAt(rhs.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Rel}, "attaches a tool visual outside promptloop")
						}
						if id, ok := node.Lhs[0].(*ast.Ident); ok && id.Name == "_" && isAttachToolResultCall(rhs) {
							r.ReportAt(rhs.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(rhs.Pos()) + ":discard"}, "discards AttachToolResult's stamped content")
						}
					}
				case *ast.ExprStmt:
					if isAttachToolResultCall(node.X) {
						r.ReportAt(node.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(node.Pos()) + ":discard"}, "discards AttachToolResult's stamped content")
					}
				case *ast.CompositeLit:
					if invariants.TypeName(node.Type) == "VisualArtifact" && setsField(node, "ToolCallID") {
						r.ReportAt(node.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(node.Pos())}, "VisualArtifact{ToolCallID: ...} bypasses the AttachToolResult stamp")
					}
				}
				return true
			})
		}
		r.Expect(producers, "tools that produce a VisualCapture")
	},
}}

func isOutVisualSelector(expr ast.Expr) bool {
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok || sel.Sel == nil || sel.Sel.Name != "Visual" {
		return false
	}
	// tctx.Out.Visual or Out.Visual
	switch x := sel.X.(type) {
	case *ast.Ident:
		return x.Name == "Out"
	case *ast.SelectorExpr:
		return x.Sel != nil && x.Sel.Name == "Out"
	default:
		return false
	}
}

func assignsVisualCapture(expr ast.Expr) bool {
	expr = stripUnary(expr)
	lit, ok := expr.(*ast.CompositeLit)
	if !ok {
		return false
	}
	switch typ := lit.Type.(type) {
	case *ast.Ident:
		return typ.Name == "VisualCapture"
	case *ast.SelectorExpr:
		return typ.Sel != nil && typ.Sel.Name == "VisualCapture"
	default:
		return false
	}
}

func stripUnary(expr ast.Expr) ast.Expr {
	for {
		u, ok := expr.(*ast.UnaryExpr)
		if !ok {
			return expr
		}
		expr = u.X
	}
}

func isAttachToolResultCall(expr ast.Expr) bool {
	call, ok := expr.(*ast.CallExpr)
	if !ok {
		return false
	}
	switch fun := call.Fun.(type) {
	case *ast.SelectorExpr:
		return fun.Sel != nil && fun.Sel.Name == "AttachToolResult"
	case *ast.Ident:
		return fun.Name == "AttachToolResult"
	default:
		return false
	}
}

// literalJSONExempt emit JSON that never reaches model context.
var literalJSONExempt = []invariants.Exemption{
	{Call: "check", Finding: "violation", Key: "internal/worker/args_digest.go", Reason: "argument hashes compared with stored ones; payload never reaches LLM"},
	{Call: "check", Finding: "violation", Key: "internal/worker/worker_rows.go", Reason: "stored worker rows, decoded before anything is shown"},
	{Call: "check", Finding: "violation", Key: "internal/worker/worker_start.go", Reason: "stored review subject, decoded before anything is shown"},
	{Call: "check", Finding: "violation", Key: "internal/session/workercompletion/worker_completion_report.go", Reason: "re-encodes tool arguments to decode them; payload never reaches LLM"},
	{Call: "check", Finding: "violation", Key: "internal/scan/output/ledger_export.go", Reason: "HTTP SARIF/OpenVEX attachment exports; not model tool output"},
	{Call: "check", Finding: "violation", Key: "internal/scan/bundled/build_identity.go", Reason: "packaged build identity hashing"},
	{Call: "check", Finding: "violation", Key: "internal/scan/bundled/consumer_finalize.go", Reason: "consumer finalization record artifact"},
	{Call: "check", Finding: "violation", Key: "internal/scan/bundled/consumer_qualification.go", Reason: "consumer qualification report artifact"},
	{Call: "check", Finding: "violation", Key: "internal/scan/bundled/release_audit.go", Reason: "offline release audit artifact"},
	{Call: "check", Finding: "violation", Key: "internal/scan/bundled/release_evidence.go", Reason: "authenticated release evidence artifact"},
	{Call: "check", Finding: "violation", Key: "internal/scan/dedup.go", Reason: "internal dedup hash; payload never reaches LLM"},
	{Call: "check", Finding: "violation", Key: "internal/scan/findings/inventory_revision.go", Reason: "inventory revision hash; payload never reaches LLM"},
	{Call: "check", Finding: "violation", Key: "internal/scan/store_results.go", Reason: "SQL persistence; payload never reaches LLM directly"},
	{Call: "check", Finding: "violation", Key: "internal/scan/store_execution.go", Reason: "SQL persistence of runtime policy and progress; payload never reaches LLM directly"},
	{Call: "check", Finding: "violation", Key: "internal/scan/result_spill.go", Reason: "oversized result_json spill file + SQLite stub; never LLM wire"},
	{Call: "check", Finding: "violation", Key: "internal/browser/filmstrip.go", Reason: "zip manifest for Den asset pack; not tool_result JSON"},
}
