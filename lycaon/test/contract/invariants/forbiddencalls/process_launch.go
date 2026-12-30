package forbiddencalls

import (
	"go/ast"
	"go/token"
	"path/filepath"
	"strconv"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var processLaunch = []invariants.Invariant{{
	Name:    "process-launches-use-the-typed-door",
	Claim:   "Process starts carry launch attribution through internal/exec unless a designated adapter owns the native launch.",
	Anchors: []invariants.Anchor{invariants.Func("internal/exec", "PrepareCommand"), invariants.Decl("internal/exec", "ExecOpts.Launch")},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/exec/descriptor_helper.go:StartDescriptorHelper:native", Reason: "Starts the designated system helper with a descriptor supplied by its caller."},
		{Call: "check", Finding: "violation", Key: "internal/exec/hostread/desktop_linux.go:read:native", Reason: "Reads the desktop proxy settings from the host settings service."},
		{Call: "check", Finding: "violation", Key: "internal/exec/prepared.go:launchEnvironment:literal", Reason: "Builds the final command environment before the registered lifecycle starts it."},
		{Call: "check", Finding: "violation", Key: "internal/exec/reaper_unix.go:startReaperLocked:native", Reason: "The reaper is the engine executable and outlives the request it watches."},
		{Call: "check", Finding: "violation", Key: "internal/exec/supervisor_linux.go:supervisorTarget.command:literal", Reason: "Reconstitutes an attributed supervisor command for the broker."},
		{Call: "check", Finding: "violation", Key: "internal/confine/boundary_darwin.go:applyAndExec:low", Reason: "Replaces the confined helper with the selected target."},
		{Call: "check", Finding: "violation", Key: "internal/confine/boundary_linux.go:probeHelper:native", Reason: "Probes confinement through the engine helper before a launch."},
		{Call: "check", Finding: "violation", Key: "internal/confine/command.go:CommandWithLaunchMark:native", Reason: "Prepares the confined helper carrying the caller's launch mark."},
		{Call: "check", Finding: "violation", Key: "internal/confine/linuxsandbox/performer_linux.go:startPerformer:low", Reason: "Starts the sandbox performer with its namespace handles."},
		{Call: "check", Finding: "violation", Key: "internal/confine/linuxsandbox/relay_linux.go:Relaunch:native", Reason: "Enters the relay through the engine's own image."},
		{Call: "check", Finding: "violation", Key: "internal/confine/linuxsandbox/relay_linux.go:Supervise:low", Reason: "Starts the target inside the relay namespace."},
		{Call: "check", Finding: "violation", Key: "internal/confine/process_attributes_unix.go:childDescriptorSoftLimit:native", Reason: "Reads the child shell descriptor limit before launch."},
		{Call: "check", Finding: "violation", Key: "internal/confine/process_exec_unix.go:execNativeTarget:low", Reason: "Replaces the confined child image with its native target."},
		{Call: "check", Finding: "violation", Key: "internal/confine/refusal_probe_darwin.go:logStreamSource.probe:native", Reason: "Runs the denial probe through the confinement helper."},
		{Call: "check", Finding: "violation", Key: "internal/confine/refusal_watch_darwin.go:logStreamSource.open:native", Reason: "Reads denial events from the system log."},
		{Call: "check", Finding: "violation", Key: "internal/launchguard/bootstrap_linux.go:RunBootstrap:literal", Reason: "Starts the bootstrap stage by inherited descriptor."},
		{Call: "check", Finding: "violation", Key: "internal/launchguard/bootstrap_notice_linux.go:startBootstrapNotice:literal", Reason: "Starts the mount intake notice process with inherited handles."},
		{Call: "check", Finding: "violation", Key: "internal/launchguard/broker_linux.go:startBrokered:low", Reason: "Performs the broker's admitted native launch."},
		{Call: "check", Finding: "violation", Key: "internal/launchguard/entry_linux.go:enterDesktop:low", Reason: "Enters the desktop image through the inherited descriptor."},
		{Call: "check", Finding: "violation", Key: "internal/launchguard/guardian_exec_linux.go:(*guardianExecSlots).execute:low", Reason: "Enters the mount intake transition through the guardian's inherited image."},
		{Call: "check", Finding: "violation", Key: "internal/launchguard/mount_source_stage_linux.go:startMountSource:literal", Reason: "Starts the process that opens the mount source."},
		{Call: "check", Finding: "violation", Key: "internal/launchguard/mount_view_stage_linux.go:startPrivateModuleView:literal", Reason: "Owns the watcher and intake processes for a private module view."},
		{Call: "check", Finding: "violation", Key: "internal/launchguard/stage_linux.go:runStage:literal", Reason: "Starts the protected entry image."},
		{Call: "check", Finding: "violation", Key: "internal/launchguard/stage_linux.go:startOrdinaryBroker:literal", Reason: "Starts the broker agent before brokered launches are available."},
		{Call: "check", Finding: "violation", Key: "internal/testutil/processfixture/startup.go:Startup:native", Reason: "Starts a disposable shell to exercise process startup in tests."},
	},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal") {
			aliases := importAliases(f.Syntax())
			prepared := preparedCommandNames(f.Syntax(), aliases)
			emptyErrorReturns := emptyOptionsErrorReturns(f.Syntax())
			ast.Inspect(f.Syntax(), func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.CallExpr:
					if isRawProcessStart(node.Fun, aliases) {
						r.ReportAt(node.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(node.Pos()) + ":native"}, "raw os/exec process start")
					}
					if isRawPreparedStart(node.Fun, prepared) {
						r.ReportAt(node.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(node.Pos()) + ":prepared"}, "prepared command bypasses the registered lifecycle")
					}
					if isLowLevelProcessStart(node.Fun, aliases) {
						r.ReportAt(node.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(node.Pos()) + ":low"}, "direct low-level process launch")
					}
					if isLauncherDirectStart(node.Fun, aliases) {
						r.ReportAt(node.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(node.Pos())}, "direct go-rod launcher start or leakless helper")
					}
				case *ast.CompositeLit:
					if isRawExecCmdLiteral(node.Type, aliases) {
						r.ReportAt(node.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(node.Pos()) + ":literal"}, "raw os/exec.Cmd literal")
					}
					if isLaunchOptionsLiteral(node.Type, f.Syntax().Name.Name, aliases) && !hasKey(node, "Launch") && !emptyErrorReturns[node] {
						r.ReportAt(node.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(node.Pos())}, "process options omit Launch")
					}
				}
				return true
			})
		}
	},
}, {
	Name:  "engine-launch-doors-route-through-the-broker",
	Claim: "Every engine launch entry point routes through the protected broker.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/exec", "relayThroughBroker"),
		invariants.GoPath("internal/exec/pipeline.go"),
		invariants.GoPath("internal/exec/supervisor_linux.go"),
	},
	Check: func(r *invariants.Run) {
		relay := invariants.Identity{Pkg: "github.com/lycaon/lycaon/internal/exec", Name: "relayThroughBroker"}
		for _, rel := range []string{"internal/exec/pipeline.go", "internal/exec/supervisor_linux.go"} {
			f := r.GoFile(rel)
			routes := false
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				if ref.Use == invariants.RefCall {
					routes = true
				}
			}, relay)
			if !routes {
				r.ReportAt(f.Syntax().Package, invariants.ID{Call: "check", Finding: "violation", Key: rel}, "%s does not route through relayThroughBroker", rel)
			}
		}
	},
}}

func importAliases(f *ast.File) map[string]string {
	out := map[string]string{}
	for _, spec := range f.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		name := filepath.Base(path)
		if spec.Name != nil {
			name = spec.Name.Name
		}
		out[name] = path
	}
	return out
}

func isRawProcessStart(expr ast.Expr, aliases map[string]string) bool {
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok || (sel.Sel.Name != "Command" && sel.Sel.Name != "CommandContext") {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && aliases[pkg.Name] == "os/exec"
}

func isLowLevelProcessStart(expr ast.Expr, aliases map[string]string) bool {
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	if !ok {
		return false
	}
	switch aliases[pkg.Name] {
	case "os":
		return sel.Sel.Name == "StartProcess"
	case "syscall", "golang.org/x/sys/unix":
		return sel.Sel.Name == "ForkExec" || sel.Sel.Name == "StartProcess" || sel.Sel.Name == "Exec"
	default:
		return false
	}
}

func isRawExecCmdLiteral(expr ast.Expr, aliases map[string]string) bool {
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Cmd" {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && aliases[pkg.Name] == "os/exec"
}

func isLauncherDirectStart(expr ast.Expr, aliases map[string]string) bool {
	hasLauncher := false
	for _, path := range aliases {
		if path == "github.com/go-rod/rod/lib/launcher" {
			hasLauncher = true
			break
		}
	}
	if !hasLauncher {
		return false
	}
	sel, ok := expr.(*ast.SelectorExpr)
	return ok && (sel.Sel.Name == "Launch" || sel.Sel.Name == "Leakless")
}

func isLaunchOptionsLiteral(expr ast.Expr, pkg string, aliases map[string]string) bool {
	switch typ := expr.(type) {
	case *ast.Ident:
		return pkg == "exec" && (typ.Name == "ExecOpts" || typ.Name == "PTYOpts")
	case *ast.SelectorExpr:
		name, ok := typ.X.(*ast.Ident)
		if !ok {
			return false
		}
		path := aliases[name.Name]
		return path == "github.com/lycaon/lycaon/internal/exec" && (typ.Sel.Name == "ExecOpts" || typ.Sel.Name == "PTYOpts") ||
			path == "github.com/lycaon/lycaon/internal/hostcmd" && typ.Sel.Name == "Request"
	default:
		return false
	}
}

func hasKey(lit *ast.CompositeLit, want string) bool {
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, ok := kv.Key.(*ast.Ident)
		if ok && key.Name == want {
			return true
		}
	}
	return false
}

// Prepared commands keep their actual start algorithm behind the registered
// lifecycle. Native Wait and specialized typed owners remain independent.
func preparedCommandNames(f *ast.File, aliases map[string]string) map[string]bool {
	names := map[string]bool{}
	ast.Inspect(f, func(node ast.Node) bool {
		assignment, ok := node.(*ast.AssignStmt)
		if !ok || len(assignment.Rhs) != 1 || len(assignment.Lhs) == 0 {
			return true
		}
		call, ok := assignment.Rhs[0].(*ast.CallExpr)
		if !ok {
			return true
		}
		selector, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || selector.Sel.Name != "PrepareCommand" {
			return true
		}
		pkg, ok := selector.X.(*ast.Ident)
		if !ok || aliases[pkg.Name] != "github.com/lycaon/lycaon/internal/exec" {
			return true
		}
		name, ok := assignment.Lhs[0].(*ast.Ident)
		if ok {
			names[name.Name] = true
		}
		return true
	})
	return names
}

func isRawPreparedStart(expr ast.Expr, names map[string]bool) bool {
	selector, ok := expr.(*ast.SelectorExpr)
	if !ok || (selector.Sel.Name != "Start" && selector.Sel.Name != "Run" && selector.Sel.Name != "Output" && selector.Sel.Name != "CombinedOutput") {
		return false
	}
	receiver, ok := selector.X.(*ast.Ident)
	return ok && names[receiver.Name]
}

// A zero options result inside an explicit non-nil error branch is not a
// launch request. Successful zero returns and populated values still need Launch.
func emptyOptionsErrorReturns(file *ast.File) map[*ast.CompositeLit]bool {
	out := map[*ast.CompositeLit]bool{}
	ast.Inspect(file, func(node ast.Node) bool {
		branch, ok := node.(*ast.IfStmt)
		if !ok {
			return true
		}
		condition, ok := branch.Cond.(*ast.BinaryExpr)
		if !ok || condition.Op != token.NEQ {
			return true
		}
		left, leftOK := condition.X.(*ast.Ident)
		right, rightOK := condition.Y.(*ast.Ident)
		if !leftOK || !rightOK || left.Name != "err" || right.Name != "nil" {
			return true
		}
		for _, statement := range branch.Body.List {
			returned, ok := statement.(*ast.ReturnStmt)
			if !ok || len(returned.Results) != 2 {
				continue
			}
			literal, ok := returned.Results[0].(*ast.CompositeLit)
			if !ok || len(literal.Elts) != 0 {
				continue
			}
			err, ok := returned.Results[1].(*ast.Ident)
			if ok && err.Name == "err" {
				out[literal] = true
			}
		}
		return true
	})
	return out
}
