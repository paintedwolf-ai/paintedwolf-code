package forbiddencalls

import (
	"go/ast"
	"go/build/constraint"
	"go/token"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const (
	relayStdout      = "internal/exec/relay_linux.go:runBrokerRelay"
	supervisorStdout = "internal/exec/supervisor_linux.go:supervisorTarget.command"
)

var engineProcess = []invariants.Invariant{{
	Name:    "engine-serving-path-never-writes-stdout",
	Claim:   "The shell closes the engine's stdout after startup; a later write can terminate the engine.",
	Anchors: []invariants.Anchor{invariants.Package("internal/startupprotocol"), invariants.Func("internal/exec", "runBrokerRelay")},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/logscli/config.go:editConfig:write", Reason: "connects the configuration editor to the command terminal"},
		{Call: "check", Finding: "violation", Key: "internal/logscli/logs.go:listCaptures:write", Reason: "lists debug captures at the command line"},
		{Call: "check", Finding: "violation", Key: "internal/logscli/logs.go:flags.colorEnabled:write", Reason: "checks the log viewer terminal for color support"},
		{Call: "check", Finding: "violation", Key: "internal/logscli/config.go:runConfig:write", Reason: "configuration command output"},
		{Call: "check", Finding: "violation", Key: "internal/logscli/logs.go:Run:write", Reason: "log viewer command output"},
		{Call: "check", Finding: "violation", Key: "internal/promptattach/docext/worker.go:runExtractionWorker:write", Reason: "returns the document extraction result"},
		{Call: "check", Finding: "violation", Key: "internal/sshproxy/proxycommand.go:RunProxyCommand:write", Reason: "forwards the SSH proxy stream"},
		{Call: "check", Finding: "violation", Key: "internal/launchguard/bootstrap_linux.go:RunBootstrap:write", Reason: "passes the bootstrap streams to the protected launcher"},
		{Call: "check", Finding: "violation", Key: "internal/launchguard/stage_linux.go:runStage:write", Reason: "passes the inherited streams to the entry process"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/adapter/flushhelper/flushhelper.go:Serve:write", Reason: "reports the flush helper result"},
		{Call: "check", Finding: "violation", Key: relayStdout, Reason: "passes the inherited streams to the launch broker"},
		{Call: "check", Finding: "violation", Key: supervisorStdout, Reason: "forwards streams to the supervised command"},
	},
	Check: func(r *invariants.Run) {
		targets := []invariants.Identity{
			{Pkg: "os", Name: "Stdout"},
			{Pkg: "github.com/go-chi/chi/v5/middleware", Name: "Logger"},
		}
		for _, f := range r.GoFiles(invariants.Production, "internal", "pkg") {
			forwarded := ChildStdoutForwarding(f.Rel, f.Syntax())
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				switch {
				case ref.Object.Is("os", "Stdout"):
					site := f.Site(ref.Pos)
					key := site + ":write"
					if sel, ok := ref.Node.(*ast.SelectorExpr); ok && forwarded[sel] {
						key = site
					}
					r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: key}, "writes to os.Stdout; engine stdout belongs to the startup protocol")
				case ref.Object.Is("github.com/go-chi/chi/v5/middleware", "Logger"):
					r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos) + ":logger"}, "chi middleware.Logger binds os.Stdout; use requestLogger()")
				}
			}, targets...)
		}
	},
}, {
	Name:    "env-truthy-has-one-spelling",
	Claim:   "Environment flags are read through configdir.EnvTruthy, one grammar.",
	Anchors: []invariants.Anchor{invariants.Func("internal/configdir", "EnvTruthy")},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/configdir/configdir.go:EnvTruthy", Reason: "defines the shared environment flag grammar"},
		{Call: "check", Finding: "violation", Key: "internal/gitexec/signing.go:gitConfigTrue", Reason: "git's own config boolean, matched to git"},
	},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal") {
			f.Funcs(func(fn *ast.FuncDecl) {
				if !returnsOnlyBool(fn) {
					return
				}
				lits := map[string]bool{}
				invariants.StringLits(fn.Body, func(_ *ast.BasicLit, value string) { lits[value] = true })
				if lits["1"] && lits["true"] {
					r.ReportAt(fn.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Rel + ":" + fn.Name.Name}, "%s parses an environment flag; call configdir.EnvTruthy", fn.Name.Name)
				}
			})
		}
	},
}}

func returnsOnlyBool(fn *ast.FuncDecl) bool {
	res := fn.Type.Results
	if res == nil || len(res.List) != 1 || len(res.List[0].Names) > 1 {
		return false
	}
	ident, ok := res.List[0].Type.(*ast.Ident)
	return ok && ident.Name == "bool"
}

// ChildStdoutForwarding returns the os.Stdout selectors that hand the
// inherited stream to a child: the broker relay's exact Send arguments and
// the supervisor's exact stream assignment.
func ChildStdoutForwarding(path string, file *ast.File) map[*ast.SelectorExpr]bool {
	allowed := map[*ast.SelectorExpr]bool{}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		site := path + ":" + fn.Name.Name
		relay := site == relayStdout && fn.Recv == nil
		supervisor := path == "internal/exec/supervisor_linux.go" && fn.Name.Name == "command" && fn.Recv != nil && len(fn.Recv.List) == 1
		if supervisor {
			receiver, ok := fn.Recv.List[0].Type.(*ast.Ident)
			supervisor = ok && receiver.Name == "supervisorTarget"
		}
		if !relay && !supervisor {
			continue
		}
		ast.Inspect(fn.Body, func(node ast.Node) bool {
			if call, ok := node.(*ast.CallExpr); ok && relay && StdoutSelector(call.Fun, "launchbroker", "Send") && len(call.Args) == 6 &&
				StdoutSelector(call.Args[2], "os", "Stdin") && StdoutSelector(call.Args[3], "os", "Stdout") && StdoutSelector(call.Args[4], "os", "Stderr") {
				allowed[call.Args[3].(*ast.SelectorExpr)] = true
			}
			if assignment, ok := node.(*ast.AssignStmt); ok && supervisor && assignment.Tok == token.ASSIGN && len(assignment.Lhs) == 3 && len(assignment.Rhs) == 3 {
				matches := true
				for i, stream := range []string{"Stdin", "Stdout", "Stderr"} {
					matches = matches && StdoutSelector(assignment.Lhs[i], "cmd", stream) && StdoutSelector(assignment.Rhs[i], "os", stream)
				}
				if matches {
					allowed[assignment.Rhs[1].(*ast.SelectorExpr)] = true
				}
			}
			return true
		})
	}
	return allowed
}

// StdoutSelector reports owner.name on an identifier.
func StdoutSelector(expr ast.Expr, owner, name string) bool {
	return invariants.SelectorName(expr) == owner+"."+name
}

const gotreesitterPkg = "github.com/odvcencio/gotreesitter"

// parsingTaggerMethods parse internally and bypass the budget like a raw
// parser. TagTree tags a tree the caller already parsed, so it is absent.
var parsingTaggerMethods = []string{"Tag", "TagStrict", "TagUTF16", "TagUTF16Bytes", "TagIncremental", "TagIncrementalStrict", "TagIncrementalUTF16", "TagIncrementalUTF16Bytes"}

// timeoutClaims are functions whose callers rely on their own internal
// deadline, as their contextcheck exemptions say.
var timeoutClaims = []struct{ dir, name string }{
	{"internal/project", "gitRemoteHash"},
	{"internal/worker", "TaskReads.Get"},
	{"internal/llm", "fetchDiscoveredModels"},
}

var hostBounds = []invariants.Invariant{{
	Name:    "parses-go-through-the-bounded-seam",
	Claim:   "Tree-sitter parses go through internal/tsparse, which applies the budget.",
	Anchors: []invariants.Anchor{invariants.Func("internal/tsparse", "Parse")},
	Exempt:  []invariants.Exemption{{Call: "check", Finding: "violation", Key: "internal/tsparse/tsparse.go:ParseWithin", Reason: "sets the parser budget and cancellation handler before parsing"}},
	Check: func(r *invariants.Run) {
		targets := []invariants.Identity{{Pkg: gotreesitterPkg, Name: "NewParser"}}
		for _, name := range parsingTaggerMethods {
			targets = append(targets, invariants.Identity{Pkg: gotreesitterPkg, Recv: "Tagger", Name: name})
		}
		for _, f := range r.GoFiles(invariants.Production, invariants.Source...) {
			if !f.Imports(gotreesitterPkg) {
				continue
			}
			r.CallsTo(f, f.Syntax(), invariants.ReportUse("unbounded parser used as a value"), func(call *ast.CallExpr, id invariants.Identity) {
				r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(call.Pos())}, "%s parses unbounded, use tsparse.Parse and tag the resulting tree", id)
			}, targets...)
		}
	},
}, {
	Name:    "bounded-timeout-claims-construct-a-deadline",
	Claim:   "A function its callers trust to bound itself constructs its deadline.",
	Anchors: timeoutClaimAnchors(),
	Check: func(r *invariants.Run) {
		deadlineTargets := []invariants.Identity{
			{Pkg: "context", Name: "WithTimeout"},
			{Pkg: "context", Name: "WithDeadline"},
		}
		for _, claim := range timeoutClaims {
			fn := r.FuncDecl(claim.dir, claim.name)
			f := r.Declaration(claim.dir, claim.name).File
			bounded := false
			r.RefsTo(f, fn.Body, func(ref invariants.Reference) {
				if ref.Use == invariants.RefCall {
					bounded = true
				}
			}, deadlineTargets...)
			if !bounded {
				r.ReportAt(fn.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(fn.Pos())}, "%s claims an internal timeout but constructs no deadline", claim.name)
			}
		}
	},
}, {
	Name:    "browser-keeps-its-launcher-process-group",
	Claim:   "Chrome stays in its launcher's process group, so a hard-killed parent's group sweep reaches it.",
	Anchors: []invariants.Anchor{invariants.Package("internal/browser"), invariants.Package("internal/browserengine")},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.AnyGo, "internal/browser", "internal/browserengine") {
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				if sel, ok := n.(*ast.SelectorExpr); ok && contains([]string{"Setpgid", "Pdeathsig", "CREATE_NEW_PROCESS_GROUP"}, sel.Sel.Name) {
					r.ReportAt(sel.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(sel.Pos())}, "sets %s; chrome stays in its launcher's group", sel.Sel.Name)
				}
				return true
			})
		}
	},
}, {
	Name:    "browser-never-resolves-from-path",
	Claim:   "The browser resolves from the environment, the bundle or the managed cache and refuses otherwise; it never searches PATH.",
	Anchors: []invariants.Anchor{invariants.Package("internal/browser"), invariants.Package("internal/browserengine")},
	Check: func(r *invariants.Run) {
		target := invariants.Identity{Pkg: "os/exec", Name: "LookPath"}
		for _, f := range r.GoFiles(invariants.AnyGo, "internal/browser", "internal/browserengine") {
			seen := make(map[ast.Node]bool)
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				seen[ref.Node] = true
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}, "exec.LookPath searches PATH")
			}, target)
			// Wrappers can also search PATH under a prefixed name.
			invariants.CallExprs(f.Syntax(), func(call *ast.CallExpr) {
				if !seen[call] && strings.HasSuffix(invariants.CalleeName(call), "LookPath") {
					r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(call.Pos())}, "%s searches PATH", invariants.CalleeName(call))
				}
			})
		}
	},
}}

func timeoutClaimAnchors() []invariants.Anchor {
	out := make([]invariants.Anchor, 0, len(timeoutClaims))
	for _, claim := range timeoutClaims {
		out = append(out, invariants.Func(claim.dir, claim.name))
	}
	return out
}

var confineHelper = []invariants.Invariant{{
	Name:  "helper-dispatch-is-confine-init",
	Claim: "The confinement helper dispatches from init in every build but the helper's own coverage main, is not exported, and refuses nesting.",
	Anchors: []invariants.Anchor{invariants.Func("internal/confine", "runHelperIfInvoked"), invariants.Func("internal/confine/confinetest", "Command"),
		invariants.Func("internal/confine", "CommandWithLaunchMark")},
	Check: func(r *invariants.Run) {
		initDispatches := false
		for _, f := range r.GoFiles(invariants.Production, "internal/confine") {
			if f.Dir != "internal/confine" || onlyInHelperMainBuild(f.Syntax()) {
				continue
			}
			f.Funcs(func(fn *ast.FuncDecl) {
				switch {
				case fn.Name.Name == "RunHelperIfInvoked":
					r.ReportAt(fn.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(fn.Pos())}, "RunHelperIfInvoked is exported; dispatch stays inside confine's init")
				case fn.Name.Name == "init" && fn.Recv == nil && mentions(fn.Body, "runHelperIfInvoked"):
					initDispatches = true
				}
			})
		}
		if !initDispatches {
			r.ReportAt(r.FuncDecl("internal/confine", "runHelperIfInvoked").Pos(), invariants.ID{Call: "check", Finding: "violation", Key: "runHelperIfInvoked"}, "no init in internal/confine calls runHelperIfInvoked")
		}
		command := r.FuncDecl("internal/confine/confinetest", "Command")
		if !mentions(command.Body, "CommandWithLaunchMark") {
			r.ReportAt(command.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: "confinetest.Command"}, "the confinement test command must delegate to CommandWithLaunchMark")
		}
		marked := r.FuncDecl("internal/confine", "CommandWithLaunchMark")
		if !mentions(marked.Body, "IsHelperInvocation") || !mentions(marked.Body, "ErrNestedHelper") {
			r.ReportAt(marked.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: marked.Name.Name}, "CommandWithLaunchMark must refuse IsHelperInvocation with ErrNestedHelper")
		}
	},
}, {
	Name:    "enable-auto-confine-is-production-opt-in",
	Claim:   "Automatic confinement is a production opt-in; tests confine explicitly.",
	Anchors: []invariants.Anchor{invariants.Func("internal/confine", "EnableAutoConfine")},
	Check: func(r *invariants.Run) {
		target := invariants.Identity{Pkg: "github.com/lycaon/lycaon/internal/confine", Name: "EnableAutoConfine"}
		production := 0
		for _, f := range r.GoFiles(invariants.AnyGo, "internal", "cmd", "pkg", "config", "test") {
			if !canName(f, target.Pkg) {
				continue
			}
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				if f.IsTest {
					r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}, "a test enables automatic confinement; confine its command explicitly, as confinetest.Command does")
				} else {
					production++
				}
			}, target)
		}
		r.Expect(production, "production EnableAutoConfine calls")
	},
}}

// onlyInHelperMainBuild reports a file compiled only under confinehelpermain,
// the helper's coverage build, which dispatches from its own main.
func onlyInHelperMainBuild(f *ast.File) bool {
	for _, group := range f.Comments {
		if group.Pos() >= f.Package {
			break
		}
		for _, c := range group.List {
			if expr, err := constraint.Parse(c.Text); err == nil {
				return requiresTag(expr, "confinehelpermain")
			}
		}
	}
	return false
}

func requiresTag(e constraint.Expr, tag string) bool {
	switch x := e.(type) {
	case *constraint.TagExpr:
		return x.Tag == tag
	case *constraint.AndExpr:
		return requiresTag(x.X, tag) || requiresTag(x.Y, tag)
	}
	return false
}

// mentions reports an identifier named name below node.
func mentions(node ast.Node, name string) bool {
	found := false
	ast.Inspect(node, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		found = found || ok && id.Name == name
		return !found
	})
	return found
}
