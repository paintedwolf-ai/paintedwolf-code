package forbiddencalls

import (
	"bytes"
	"go/ast"
	"go/token"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const datamarkPkg = "github.com/lycaon/lycaon/internal/datamark"

// coordinatorSurfaceLiterals are surface ids and mode refs declared by the
// flow catalog.
var coordinatorSurfaceLiterals = []string{
	"implement_routing", "implement_dispatch", "implement_synthesis", "implement_investigate", "implement_overlay_promote",
	"implement_park", "workflow_compose", "plan_stub", "plan_research", "plan_approve", "await_user", "plan_execute",
	"implement-investigate", "implement-overlay-promote", "implement-synthesis", "implement-dispatch", "implement-routing",
	"implement-park", "compose",
}

// stablePrefixFuncs build the cached prompt prefix; whole files are named by
// their path.
var stablePrefixFuncs = []struct{ dir, name string }{
	{"internal/coordinator/assembly", "turnContextAssembler.prependTransitionInject"},
	{"internal/coordinator/assembly", "markPromptCacheBreakpoints"},
	{"internal/coordinator/assembly", "turnContextAssembler.appendPreHistorySystemInjects"},
}

var stablePrefixFiles = []string{
	"internal/coordinator/assembly/tripartite_prompt.go",
	"internal/coordinator/inject/execution_mode_prompt.go",
}

var prompts = []invariants.Invariant{{
	// The retrieval delimiter has one implementation; a second would be a
	// second boundary for the model to learn.
	Name:    "retrieval-marker-has-one-implementation",
	Claim:   "The retrieval delimiter has one implementation, a second would be a second boundary for the model to learn.",
	Anchors: []invariants.Anchor{invariants.Func("internal/datamark", "Frame")},
	Exempt: []invariants.Exemption{
		{Key: "internal/datamark/datamark.go:Frame", Reason: "constructs the shared retrieval frame"},
	},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal") {
			if offset := bytes.IndexAny(f.Bytes(), "⟪⟫"); offset >= 0 {
				pos := f.Syntax().FileStart + token.Pos(offset)
				r.ReportAt(pos, f.Site(pos), "%s writes the retrieval delimiter outside internal/datamark", f.Rel)
			}
		}
	},
}, {
	// Marking happens where content becomes a message; a handler that marks
	// its own output caches a nonce and is wrapped twice.
	Name:    "tool-handlers-do-not-mark-their-own-output",
	Claim:   "Marking happens where content becomes a message, a handler that marks its own output caches a nonce and is wrapped twice.",
	Anchors: []invariants.Anchor{invariants.Func("internal/datamark", "Frame")},
	Check: func(r *invariants.Run) {
		frame := invariants.Identity{Pkg: datamarkPkg, Name: "Frame"}
		for _, f := range r.GoFiles(invariants.Production, "internal/webresearch", "internal/mcp", "internal/tools") {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, f.Site(ref.Pos), "a tool handler marks its own output; marking belongs to the message seam")
			}, frame)
		}
	},
}, {
	// Surface ids and mode refs come from the flow catalog; coordinator code
	// names them only where the catalog is loaded and evaluated.
	Name:    "coordinator-flow-surface-literal-containment",
	Claim:   "Surface ids and mode refs come from the flow catalog, coordinator code names them only where the catalog is loaded and evaluated.",
	Anchors: []invariants.Anchor{invariants.Package("internal/coordinator/surface")},
	Exempt:  surfaceLiteralFiles(),
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal/coordinator") {
			invariants.StringLits(f.Syntax(), func(lit *ast.BasicLit, value string) {
				if contains(coordinatorSurfaceLiterals, value) {
					r.ReportAt(lit.Pos(), f.Rel, "surface or mode literal %q outside the flow catalog code", value)
				}
			})
		}
	},
}, {
	// The stable prompt prefix is cache-keyed: no clock, randomness or fresh
	// ids, and no map iteration order.
	Name:    "stable-prefix-has-no-silent-invalidators",
	Claim:   "The stable prompt prefix is cache-keyed: no clock, randomness or fresh ids, and no map iteration order.",
	Anchors: stablePrefixAnchors(),
	Check: func(r *invariants.Run) {
		scan := func(f *invariants.GoFile, fn *ast.FuncDecl) {
			invariants.CallExprs(fn.Body, func(call *ast.CallExpr) {
				res := r.ResolveCall(f, call)
				if !res.IsResolved() {
					return
				}
				id := res.Object
				if id.Recv != "" {
					return
				}
				switch {
				case id.Pkg == "math/rand" || id.Pkg == "math/rand/v2" || id.Pkg == "crypto/rand",
					id.Pkg == "time" && (id.Name == "Now" || id.Name == "Since"),
					id.Pkg == "github.com/google/uuid" && strings.HasPrefix(id.Name, "New"):
					r.ReportAt(call.Pos(), f.Site(call.Pos()), "%s calls %s.%s on the stable prefix", fn.Name.Name, id.Pkg, id.Name)
				}
			})
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if loop, ok := n.(*ast.RangeStmt); ok && loop.Value != nil {
					if id, ok := loop.X.(*ast.Ident); ok && (id.Name == "vars" || id.Name == "surfaceVars") {
						r.ReportAt(loop.Pos(), f.Site(loop.Pos()), "%s ranges over %s; iterate a sorted key copy", fn.Name.Name, id.Name)
					}
				}
				return true
			})
		}
		for _, target := range stablePrefixFuncs {
			scan(r.Declaration(target.dir, target.name).File, r.FuncDecl(target.dir, target.name))
		}
		for _, rel := range stablePrefixFiles {
			f := r.GoFile(rel)
			f.Funcs(func(fn *ast.FuncDecl) { scan(f, fn) })
		}
	},
}}

func surfaceLiteralFiles() []invariants.Exemption {
	files := []string{
		"internal/coordinator/surface/profile.go",
		"internal/coordinator/surface/envelope.go",
		"internal/coordinator/surface/execution_mode_state.go",
		"internal/coordinator/assembly/prompt_dump.go",
		"internal/coordinator/promptloop/run_stages.go",
	}
	out := make([]invariants.Exemption, 0, len(files))
	for _, file := range files {
		out = append(out, invariants.Exemption{Key: file, Reason: "loads, evaluates or dispatches on the flow catalog's surfaces"})
	}
	return out
}

func stablePrefixAnchors() []invariants.Anchor {
	out := goPaths(stablePrefixFiles)
	for _, target := range stablePrefixFuncs {
		out = append(out, invariants.Func(target.dir, target.name))
	}
	return out
}

// synthesisEvidenceFiles assemble the worker union a synthesis reads.
var synthesisEvidenceFiles = []string{
	"internal/survey/synthesis_snapshot.go",
	"internal/survey/synthesis_curate.go",
	"internal/survey/synthesis_evidence.go",
	"internal/workflow/review/fanout_evidence.go",
	"internal/session/closeoutassembly/synthesis_evidence.go",
}

var promptInputs = []invariants.Invariant{{
	// The prompt cache keys on rendered content; a render that reads the
	// clock misses every time. A timestamp is an explicit parameter.
	Name:    "prompt-rendering-has-no-wall-clock-calls",
	Claim:   "The prompt cache keys on rendered content, a render that reads the clock misses every time.",
	Anchors: []invariants.Anchor{invariants.Package("internal/prompts")},
	Check: func(r *invariants.Run) {
		wallClockTargets := []invariants.Identity{
			{Pkg: "time", Name: "Now"},
			{Pkg: "time", Name: "Since"},
			{Pkg: "time", Name: "Until"},
		}
		for _, f := range r.GoFiles(invariants.Production, "internal/prompts") {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, f.Site(ref.Pos), "time.%s on the prompt render path; take the time as a parameter", ref.Object.Name)
			}, wallClockTargets...)
		}
	},
}, {
	// Worker planning spawns and prompts children through its ports, not
	// the session service directly.
	Name:    "worker-planning-does-not-spawn-through-sessions",
	Claim:   "Worker planning spawns and prompts children through its ports, not the session service directly.",
	Anchors: []invariants.Anchor{invariants.Package("internal/workerplan"), invariants.Package("internal/workertopology")},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal/workerplan", "internal/workertopology") {
			// Match by callee name so calls through local session interfaces are
			// caught alongside direct *Service calls.
			invariants.CallExprs(f.Syntax(), func(call *ast.CallExpr) {
				if name := invariants.CalleeName(call); name == "SpawnChild" || name == "Prompt" {
					r.ReportAt(call.Pos(), f.Site(call.Pos()), "calls %s on sessions directly", name)
				}
			})
		}
	},
}, {
	// Synthesis reads the whole worker union; summarizing or compacting it
	// first drops evidence the verdict cites.
	Name:    "synthesis-evidence-is-not-summarized",
	Claim:   "Synthesis reads the whole worker union, summarizing or compacting it first drops evidence the verdict cites.",
	Anchors: goPaths(synthesisEvidenceFiles),
	Check: func(r *invariants.Run) {
		for _, rel := range synthesisEvidenceFiles {
			f := r.GoFile(rel)
			invariants.CallExprs(f.Syntax(), func(call *ast.CallExpr) {
				if name := invariants.CalleeName(call); name == "Summarize" || name == "Compact" {
					r.ReportAt(call.Pos(), f.Site(call.Pos()), "%s on the worker union", name)
				}
			})
		}
	},
}}

var workflowVersion = []invariants.Invariant{{
	Name:    "workflow-version-is-not-branched-on",
	Claim:   "Workflow version is metadata and does not select execution behavior.",
	Anchors: []invariants.Anchor{invariants.Package("internal/workflow/definition"), invariants.Package("internal/coordinator/anchor")},
	Exempt: []invariants.Exemption{
		{Key: "internal/eval/toolusage/generate.go:startWorkflowRequest", Reason: "checks that the harness started the requested workflow"},
		{Key: "internal/eval/toolusage/suite_workflow_execution.go:runWorkflowScenario", Reason: "checks that the scenario ran the requested workflow"},
		{Key: "internal/releasecontract/pack_versions.go:checkPackFactFloor", Reason: "validates release version floors"},
		{Key: "internal/releasecontract/release_check.go:checkReleasedWorkflow", Reason: "validates changes to released workflow manifests"},
		{Key: "internal/timelinearchive/timelinearchivetest/archive.go:Unpack", Reason: "validates a timeline archive format version"},
		{Key: "internal/workflow/definition/manifest_tier.go:ValidateAmbientAttachBijection", Reason: "verifies the ambient workflow binding against the manifest"},
		{Key: "internal/workflow/invoke_child.go:InvokeChild", Reason: "matches an existing child run to the requested workflow identity"},
	},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal") {
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.BinaryExpr:
					if comparesWorkflowVersion(node) {
						r.ReportAt(node.Pos(), f.Site(node.Pos()), "compares a workflow version")
					}
				case *ast.SwitchStmt:
					if node.Tag != nil && isWorkflowVersionExpr(node.Tag) {
						r.ReportAt(node.Pos(), f.Site(node.Pos()), "switches on a workflow version")
					}
				case *ast.CallExpr:
					hasVersionArg := false
					for _, arg := range node.Args {
						if isWorkflowVersionExpr(arg) {
							hasVersionArg = true
							break
						}
					}
					if hasVersionArg && isProhibitedVersionFunc(r, f, node.Fun) {
						r.ReportAt(node.Pos(), f.Site(node.Pos()), "parses or matches a workflow version")
					}
				}
				return true
			})
		}
	},
}}

func isProhibitedVersionFunc(r *invariants.Run, f *invariants.GoFile, fun ast.Expr) bool {
	if _, ok := ast.Unparen(fun).(*ast.SelectorExpr); !ok {
		return false
	}
	id, ok := r.Qualified(f, fun)
	if !ok {
		return false
	}
	if id.Pkg == "strings" {
		return contains([]string{"HasPrefix", "HasSuffix", "Contains", "EqualFold", "Split", "CutPrefix", "CutSuffix"}, id.Name)
	}
	return strings.Contains(strings.ToLower(id.Pkg), "semver")
}

// comparesWorkflowVersion reports an equality or ordering comparison on a
// workflow version. Emptiness checks (v == "" or v != "") are input validation.
func comparesWorkflowVersion(bin *ast.BinaryExpr) bool {
	switch bin.Op {
	case token.EQL, token.NEQ:
		if isEmptyStringLiteral(bin.X) || isEmptyStringLiteral(bin.Y) {
			return false
		}
	case token.LSS, token.GTR, token.LEQ, token.GEQ:
	default:
		return false
	}
	return isWorkflowVersionExpr(bin.X) || isWorkflowVersionExpr(bin.Y)
}

func isEmptyStringLiteral(expr ast.Expr) bool {
	lit, ok := expr.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return false
	}
	return lit.Value == `""` || lit.Value == `''`
}

func isWorkflowVersionExpr(expr ast.Expr) bool {
	if expr == nil {
		return false
	}
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	switch sel.Sel.Name {
	case "WorkflowVersion":
		return true
	case "Version":
		// A Version field counts only on a manifest or workflow descriptor.
		if ident, ok := sel.X.(*ast.Ident); ok {
			lower := strings.ToLower(ident.Name)
			return strings.Contains(lower, "manifest") || lower == "m" || strings.Contains(lower, "wf")
		}
	}
	return false
}
