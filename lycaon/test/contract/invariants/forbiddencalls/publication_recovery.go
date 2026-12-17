package forbiddencalls

import (
	"fmt"
	"go/ast"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const (
	nativeCommandDir = "internal/tools/native/command"
	nativeCommandPkg = "github.com/lycaon/lycaon/internal/tools/native/command"
	cmdProgramPkg    = "github.com/lycaon/lycaon/internal/commandprogram"
	toolExecPkg      = "github.com/lycaon/lycaon/internal/toolexecution"
	bgProcessPkg     = "github.com/lycaon/lycaon/internal/bgprocess"
	internalExecPkg  = "github.com/lycaon/lycaon/internal/exec"
	scratchDir       = "internal/scratch"
	scratchPkg       = "github.com/lycaon/lycaon/internal/scratch"
)

var recoveryRootNames = map[string]bool{
	"ProgramRuntime.RecoverProgramPublications": true,
	"ProgramRuntime.recoverProgramPublication":  true,
	"ProgramRuntime.materializeProgramOutputs":  true,
}

var forbiddenCommandEntrypoints = map[string]bool{
	"ProgramRuntime.Run":                true,
	"ProgramRuntime.beginProgram":       true,
	"ProgramRuntime.bindProgramSurface": true,
	"settleProgram":                     true,
	"ProgramDispatcher.Launch":          true,
	"ProgramDispatcher.Invoke":          true,
	"ProgramDispatcher.invokeNative":    true,
	"ProgramDispatcher.invokeExternal":  true,
	"ProgramDispatcher.invokeBuiltin":   true,
	"ProgramDispatcher.start":           true,
	"CommandTool.Run":                   true,
}

var publicationRecovery = []invariants.Invariant{{
	// Publication recovery replays sealed output publication only; it must not
	// reach ordinary program execution or process-launch entry points.
	Name: "publication-recovery-never-reexecutes-or-launches",
	Anchors: []invariants.Anchor{
		invariants.Func(nativeCommandDir, "ProgramRuntime.RecoverProgramPublications"),
		invariants.Func(nativeCommandDir, "ProgramRuntime.recoverProgramPublication"),
		invariants.Func(nativeCommandDir, "ProgramRuntime.materializeProgramOutputs"),
	},
	Check: checkPublicationRecoveryIsolation,
}, {
	// Every $output file is a retained program output: its bytes were
	// screened before retention and recovery replays it after a restart.
	// Materialization is therefore the only writer of the session's view.
	Name: "command-outputs-publish-through-materialization",
	Anchors: []invariants.Anchor{
		invariants.Func(scratchDir, "PublishCommandOutput"),
		invariants.Func(nativeCommandDir, "ProgramRuntime.materializeProgramOutputs"),
	},
	Check: checkCommandOutputPublisher,
}}

func checkCommandOutputPublisher(r *invariants.Run) {
	const door = "ProgramRuntime.materializeProgramOutputs"
	refs := 0
	for _, f := range r.GoFiles(invariants.Production, ".") {
		f.Selectors(f.Syntax(), func(sel *ast.SelectorExpr, pkg, name string) {
			if pkg != scratchPkg || name != "PublishCommandOutput" {
				return
			}
			if fn := f.EnclosingFunc(sel.Pos()); f.Dir == nativeCommandDir && fn != nil && invariants.FuncName(fn) == door {
				refs++
				return
			}
			r.ReportAt(sel.Pos(), "scratch.PublishCommandOutput must be reached through %s, which publishes only retained, screened program outputs", door)
		})
	}
	r.Expect(refs, "scratch.PublishCommandOutput references inside "+door)
}

type recoveryNode struct {
	fn   *types.Func
	root string
}

func checkPublicationRecoveryIsolation(r *invariants.Run) {
	pkg := r.TypedPackage(nativeCommandDir)
	decls := map[*types.Func]*ast.FuncDecl{}
	var queue []recoveryNode
	seen := map[*types.Func]bool{}

	for _, f := range pkg.Files {
		for _, decl := range f.Syntax().Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			obj, ok := pkg.Info.Defs[fn.Name].(*types.Func)
			if !ok {
				continue
			}
			decls[obj] = fn
			if key := funcKey(fn); recoveryRootNames[key] {
				seen[obj] = true
				queue = append(queue, recoveryNode{fn: obj, root: key})
			}
		}
	}
	r.Expect(len(queue), "publication recovery root functions")

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		decl := decls[cur.fn]
		if decl == nil || decl.Body == nil {
			continue
		}
		curKey := typedFuncKey(cur.fn)
		report := func(call *ast.CallExpr, reason string) {
			if curKey == cur.root {
				r.ReportAt(call.Pos(), "%s reaches %s", cur.root, reason)
				return
			}
			r.ReportAt(call.Pos(), "%s reaches %s via %s", cur.root, reason, curKey)
		}
		ast.Inspect(decl.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if reason := forbiddenRecoveryFieldCall(pkg, call); reason != "" {
				report(call, reason)
				return true
			}
			callee := pkg.Callee(call)
			if callee == nil {
				return true
			}
			if reason := forbiddenRecoveryCallee(callee); reason != "" {
				report(call, reason)
				return true
			}
			if callee.Pkg() == pkg.Types && !seen[callee] {
				if _, hasBody := decls[callee]; hasBody {
					seen[callee] = true
					queue = append(queue, recoveryNode{fn: callee, root: cur.root})
				}
			}
			return true
		})
	}
}

func funcKey(fn *ast.FuncDecl) string {
	if recv := invariants.ReceiverType(fn); recv != "" {
		return recv + "." + fn.Name.Name
	}
	return fn.Name.Name
}

func typedFuncKey(fn *types.Func) string {
	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig.Recv() == nil {
		return fn.Name()
	}
	t := sig.Recv().Type()
	if ptr, isPtr := t.(*types.Pointer); isPtr {
		t = ptr.Elem()
	}
	if named, isNamed := t.(*types.Named); isNamed {
		return named.Obj().Name() + "." + fn.Name()
	}
	return fn.Name()
}

func forbiddenRecoveryFieldCall(pkg *invariants.TypedPackage, call *ast.CallExpr) string {
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Evaluate" {
		return ""
	}
	s := pkg.Info.Selections[sel]
	if s == nil || s.Kind() != types.FieldVal {
		return ""
	}
	recv := s.Recv()
	if ptr, isPtr := recv.(*types.Pointer); isPtr {
		recv = ptr.Elem()
	}
	if named, ok := recv.(*types.Named); ok && named.Obj().Name() == "ProgramRuntime" {
		return "ProgramRuntime.Evaluate"
	}
	return ""
}

func forbiddenRecoveryCallee(fn *types.Func) string {
	if fn == nil || fn.Pkg() == nil {
		return ""
	}
	pkgPath := fn.Pkg().Path()
	key := typedFuncKey(fn)

	switch pkgPath {
	case nativeCommandPkg:
		if forbiddenCommandEntrypoints[key] {
			return fmt.Sprintf("command execution entrypoint %s", key)
		}
	case cmdProgramPkg:
		if key == "Evaluate" {
			return fmt.Sprintf("program evaluator %s.%s", pkgPath, key)
		}
	case toolExecPkg:
		if key == "Executor.Invoke" || key == "Executor.InvokeNative" {
			return fmt.Sprintf("tool execution entrypoint %s.%s", pkgPath, key)
		}
	case bgProcessPkg:
		if key == "Registry.StartProgram" {
			return fmt.Sprintf("background launch entrypoint %s.%s", pkgPath, key)
		}
	}
	if launchesProcess(fn) {
		return fmt.Sprintf("%s process launch %s", pkgPath, key)
	}
	return ""
}

// launchesProcess reports a function that builds or starts a process: any
// os/exec function or Cmd method, or an internal/exec function that takes a
// prepared Cmd or the launch authority every typed start carries. Low-level
// os and syscall starts are refused outright by process-launches-use-the-typed-door.
func launchesProcess(fn *types.Func) bool {
	sig, ok := fn.Type().(*types.Signature)
	if !ok {
		return false
	}
	switch fn.Pkg().Path() {
	case "os/exec":
		return sig.Recv() != nil && isNamed(sig.Recv().Type(), "os/exec", "Cmd") || tupleHas(sig.Results(), isExecCmd)
	case internalExecPkg:
		return tupleHas(sig.Params(), func(t types.Type) bool { return isExecCmd(t) || carriesLaunchPlan(t) })
	}
	return false
}

func tupleHas(tuple *types.Tuple, match func(types.Type) bool) bool {
	for i := range tuple.Len() {
		if match(tuple.At(i).Type()) {
			return true
		}
	}
	return false
}

func isExecCmd(t types.Type) bool { return isNamed(t, "os/exec", "Cmd") }

func carriesLaunchPlan(t types.Type) bool {
	if isNamed(t, internalExecPkg, "LaunchPlan") {
		return true
	}
	st, ok := t.Underlying().(*types.Struct)
	if !ok {
		return false
	}
	for i := range st.NumFields() {
		if isNamed(st.Field(i).Type(), internalExecPkg, "LaunchPlan") {
			return true
		}
	}
	return false
}

func isNamed(t types.Type, pkgPath, name string) bool {
	if ptr, ok := t.(*types.Pointer); ok {
		t = ptr.Elem()
	}
	named, ok := t.(*types.Named)
	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == pkgPath && named.Obj().Name() == name
}
