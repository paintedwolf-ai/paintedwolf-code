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
	"ProgramRuntime.settleProgram":      true,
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
	Name:  "publication-recovery-never-reexecutes-or-launches",
	Claim: "Publication recovery replays sealed output publication only; it must not reach ordinary program execution or process-launch entry points.",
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
	Name:  "command-outputs-publish-through-materialization",
	Claim: "Every $output file is a retained program output: its bytes were screened before retention and recovery replays it after a restart.",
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
		r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
			if fn := f.EnclosingFunc(ref.Pos); f.Dir == nativeCommandDir && fn != nil && invariants.FuncName(fn) == door {
				refs++
				return
			}
			r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(ref.Pos)}, "scratch.PublishCommandOutput must be reached through %s, which publishes only retained, screened program outputs", door)
		}, invariants.Identity{Pkg: scratchPkg, Name: "PublishCommandOutput"})
	}
	r.Expect(refs, "scratch.PublishCommandOutput references inside "+door)
}

type recoveryNode struct {
	id   invariants.Identity
	root string
}

type recoveryDecl struct {
	file *invariants.GoFile
	fn   *ast.FuncDecl
}

func checkPublicationRecoveryIsolation(r *invariants.Run) {
	pkg := r.TypedPackage(nativeCommandDir)
	decls := map[invariants.Identity]recoveryDecl{}
	var queue []recoveryNode
	seen := map[invariants.Identity]bool{}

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
			id, _, ok := invariants.IdentityOf(obj)
			if !ok {
				continue
			}
			decls[id] = recoveryDecl{file: f, fn: fn}
			if key := funcKey(fn); recoveryRootNames[key] {
				seen[id] = true
				queue = append(queue, recoveryNode{id: id, root: key})
			}
		}
	}
	r.Expect(len(queue), "publication recovery root functions")

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		decl := decls[cur.id]
		if decl.fn == nil || decl.fn.Body == nil {
			continue
		}
		curKey := identityKey(cur.id)
		report := func(call *ast.CallExpr, reason string) {
			if curKey == cur.root {
				r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(call.Pos())}, "%s reaches %s", cur.root, reason)
				return
			}
			r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(call.Pos())}, "%s reaches %s via %s", cur.root, reason, curKey)
		}
		ast.Inspect(decl.fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if reason := forbiddenRecoveryFieldCall(pkg, call); reason != "" {
				report(call, reason)
				return true
			}
			res := r.ResolveCall(decl.file, call)
			if !res.IsResolved() {
				return true
			}
			callee := res.Object
			if reason := forbiddenRecoveryCallee(callee); reason != "" {
				report(call, reason)
				return true
			}
			if callee.Pkg == pkg.Path && !seen[callee] {
				if _, hasBody := decls[callee]; hasBody {
					seen[callee] = true
					queue = append(queue, recoveryNode{id: callee, root: cur.root})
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

func identityKey(id invariants.Identity) string {
	if id.Recv != "" {
		return id.Recv + "." + id.Name
	}
	return id.Name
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

func forbiddenRecoveryCallee(id invariants.Identity) string {
	if id.Pkg == "" {
		return ""
	}
	pkgPath := id.Pkg
	key := identityKey(id)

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
	case internalExecPkg:
		if key == "PrepareCommand" || key == "StartPrepared" || key == "StartPipelineAsync" || key == "Run" {
			return fmt.Sprintf("process launch entrypoint %s.%s", pkgPath, key)
		}
	case "os/exec":
		if key == "Command" || key == "CommandContext" || key == "Cmd.Start" || key == "Cmd.Run" || key == "Cmd.Output" || key == "Cmd.CombinedOutput" {
			return fmt.Sprintf("os/exec process launch %s", key)
		}
	case "os":
		if key == "StartProcess" {
			return "os.StartProcess"
		}
	case "syscall", "golang.org/x/sys/unix":
		if key == "ForkExec" || key == "StartProcess" || key == "Exec" {
			return fmt.Sprintf("%s.%s", pkgPath, key)
		}
	}
	return ""
}
