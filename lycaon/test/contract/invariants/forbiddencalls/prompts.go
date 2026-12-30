package forbiddencalls

import (
	"go/ast"
	"go/token"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

const datamarkPkg = "github.com/lycaon/lycaon/internal/datamark"

const surfaceCatalog = "lycaon/config/" + string(config.CoordinatorSurface)

// surfaceLiterals are the surface ids and mode refs that the catalog declares.
func surfaceLiterals(r *invariants.Run) map[string]bool {
	var rows map[string]surfacecatalog.Surface
	r.Must(yaml.Unmarshal(r.Bytes(surfaceCatalog), &rows))
	r.Expect(len(rows), "coordinator surfaces")
	out := map[string]bool{}
	for id, row := range rows {
		out[id] = true
		if row.ModeRef != "" {
			out[row.ModeRef] = true
		}
	}
	return out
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
	Name:    "retrieval-marker-has-one-implementation",
	Claim:   "The retrieval delimiter has one implementation; a second would be a second boundary for the model to learn.",
	Anchors: []invariants.Anchor{invariants.Func("internal/datamark", "Frame")},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/datamark/datamark.go:Frame", Reason: "constructs the shared retrieval frame"},
	},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal") {
			reported := map[token.Pos]bool{}
			invariants.StringLits(f.Syntax(), func(lit *ast.BasicLit, value string) {
				if strings.ContainsAny(value, "⟪⟫") {
					reported[lit.Pos()] = true
					r.ReportAt(lit.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(lit.Pos())}, "%s writes the retrieval delimiter outside internal/datamark", f.Rel)
				}
			})
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				lit, ok := n.(*ast.BasicLit)
				if !ok || lit.Kind != token.CHAR || reported[lit.Pos()] {
					return true
				}
				if unquoted, err := strconv.Unquote(lit.Value); err == nil && strings.ContainsAny(unquoted, "⟪⟫") {
					reported[lit.Pos()] = true
					r.ReportAt(lit.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(lit.Pos())}, "%s writes the retrieval delimiter outside internal/datamark", f.Rel)
				}
				return true
			})
		}
	},
}, {
	Name:    "tool-handlers-do-not-mark-their-own-output",
	Claim:   "Marking happens where content becomes a message; a handler that marks its own output caches a nonce and is wrapped twice.",
	Anchors: []invariants.Anchor{invariants.Func("internal/datamark", "Frame")},
	Check: func(r *invariants.Run) {
		frame := invariants.Identity{Pkg: datamarkPkg, Name: "Frame"}
		for _, f := range r.GoFiles(invariants.Production, "internal/webresearch", "internal/mcp", "internal/tools") {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}, "a tool handler marks its own output; marking belongs to the message seam")
			}, frame)
		}
	},
}, {
	Name:    "coordinator-flow-surface-literal-containment",
	Claim:   "Surface ids and mode refs come from the flow catalog; coordinator code names them only where the catalog is loaded and evaluated.",
	Anchors: []invariants.Anchor{invariants.Package("internal/coordinator/surface"), invariants.File(surfaceCatalog)},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/coordinator/surface/envelope.go", Reason: "names the surfaces whose tool results the host wraps"},
		{Call: "check", Finding: "violation", Key: "internal/coordinator/surfacecatalog/catalog.go", Reason: "names the reserved row that no turn selects"},
		{Call: "check", Finding: "violation", Key: "internal/coordinator/assembly/prompt_dump.go", Reason: "loads, evaluates or dispatches on the flow catalog's surfaces"},
	},
	Check: func(r *invariants.Run) {
		declared := surfaceLiterals(r)
		for _, f := range r.GoFiles(invariants.Production, "internal/coordinator") {
			invariants.StringLits(f.Syntax(), func(lit *ast.BasicLit, value string) {
				if declared[value] {
					r.ReportAt(lit.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Rel}, "surface or mode literal %q outside the flow catalog code", value)
				}
			})
		}
	},
}, {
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
					r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(call.Pos())}, "%s calls %s.%s on the stable prefix", fn.Name.Name, id.Pkg, id.Name)
				}
			})
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if loop, ok := n.(*ast.RangeStmt); ok && loop.Value != nil {
					if id, ok := loop.X.(*ast.Ident); ok && (id.Name == "vars" || id.Name == "surfaceVars") {
						r.ReportAt(loop.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(loop.Pos())}, "%s ranges over %s; iterate a sorted key copy", fn.Name.Name, id.Name)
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

func stablePrefixAnchors() []invariants.Anchor {
	out := goPaths(stablePrefixFiles)
	for _, target := range stablePrefixFuncs {
		out = append(out, invariants.Func(target.dir, target.name))
	}
	return out
}

// synthesisPackages assemble the worker union that a synthesis reads.
var synthesisPackages = []string{"internal/survey", "internal/workflow/review", "internal/session/closeoutassembly"}

var promptInputs = []invariants.Invariant{{
	Name:    "prompt-rendering-has-no-wall-clock-calls",
	Claim:   "The prompt cache keys on rendered content; a render that reads the clock misses every time.",
	Anchors: []invariants.Anchor{invariants.Package("internal/prompts")},
	Check: func(r *invariants.Run) {
		wallClockTargets := []invariants.Identity{
			{Pkg: "time", Name: "Now"},
			{Pkg: "time", Name: "Since"},
			{Pkg: "time", Name: "Until"},
		}
		for _, f := range r.GoFiles(invariants.Production, "internal/prompts") {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}, "time.%s on the prompt render path; take the time as a parameter", ref.Object.Name)
			}, wallClockTargets...)
		}
	},
}, {
	Name:    "worker-planning-does-not-spawn-through-sessions",
	Claim:   "Worker planning spawns and prompts children through its ports, not the session service directly.",
	Anchors: []invariants.Anchor{invariants.Package("internal/workerplan"), invariants.Package("internal/workertopology")},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal/workerplan", "internal/workertopology") {
			// Match by callee name so calls through local session interfaces are
			// caught alongside direct *Service calls.
			invariants.CallExprs(f.Syntax(), func(call *ast.CallExpr) {
				if name := invariants.CalleeName(call); name == "SpawnChild" || name == "Prompt" {
					r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(call.Pos())}, "calls %s on sessions directly", name)
				}
			})
		}
	},
}, {
	Name:    "synthesis-evidence-is-not-summarized",
	Claim:   "Synthesis reads the whole worker union; summarizing or compacting it first drops evidence the verdict cites.",
	Anchors: []invariants.Anchor{invariants.Package("internal/survey"), invariants.Package("internal/workflow/review"), invariants.Package("internal/session/closeoutassembly")},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/workflow/review/run_coverage.go:scanCoverageFacts", Reason: "groups scan warnings for the coverage note, which holds no worker result"},
	},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, synthesisPackages...) {
			invariants.CallExprs(f.Syntax(), func(call *ast.CallExpr) {
				if id, ok := r.Qualified(f, call.Fun); ok && id.Pkg == "slices" {
					return
				}
				if name := invariants.CalleeName(call); name == "Summarize" || name == "Compact" {
					r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(call.Pos())}, "%s on the worker union", name)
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
		{Call: "check", Finding: "violation", Key: "internal/eval/toolusage/generate.go:(*liveClient).startWorkflowRequest", Reason: "checks that the harness started the requested workflow"},
		{Call: "check", Finding: "violation", Key: "internal/eval/toolusage/suite_workflow_execution.go:(*liveClient).runWorkflowScenario", Reason: "checks that the scenario ran the requested workflow"},
		{Call: "check", Finding: "violation", Key: "internal/releasecontract/pack_versions.go:checkPackFactFloor", Reason: "validates release version floors"},
		{Call: "check", Finding: "violation", Key: "internal/releasecontract/release_check.go:checkReleasedWorkflow", Reason: "validates changes to released workflow manifests"},
		{Call: "check", Finding: "violation", Key: "internal/timelinearchive/timelinearchivetest/archive.go:Unpack", Reason: "validates a timeline archive format version"},
		{Call: "check", Finding: "violation", Key: "internal/workflow/definition/manifest_tier.go:ValidateAmbientAttachBijection", Reason: "verifies the ambient workflow binding against the manifest"},
		{Call: "check", Finding: "violation", Key: "internal/workflow/invoke_child.go:(*Children).invokeChild", Reason: "matches an existing child run to the requested workflow identity"},
	},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal") {
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.BinaryExpr:
					if comparesWorkflowVersion(node) {
						r.ReportAt(node.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(node.Pos())}, "compares a workflow version")
					}
				case *ast.SwitchStmt:
					if node.Tag != nil && isWorkflowVersionExpr(node.Tag) {
						r.ReportAt(node.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(node.Pos())}, "switches on a workflow version")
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
						r.ReportAt(node.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(node.Pos())}, "parses or matches a workflow version")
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
