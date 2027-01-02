package forbiddencalls

import (
	"cmp"
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"slices"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const (
	lifecyclePackage = "github.com/lycaon/lycaon/internal/bloblifecycle."
	workspacePackage = "github.com/lycaon/lycaon/internal/workspace."
	heldFolderType   = workspacePackage + "HeldFolder"
)

// handsOver reports a function that returns a release, so that its caller holds what it took.
func handsOver(fn *types.Func) bool {
	signature, ok := fn.Type().(*types.Signature)
	if !ok {
		return false
	}
	for result := range signature.Results().Variables() {
		if release, ok := result.Type().Underlying().(*types.Signature); ok && release.Params().Len() == 0 && release.Results().Len() == 0 {
			return true
		}
	}
	return false
}

func isHeldFolderType(t types.Type) bool {
	if ptr, ok := t.(*types.Pointer); ok {
		t = ptr.Elem()
	}
	named, ok := t.(*types.Named)
	if !ok {
		return false
	}
	obj := named.Obj()
	return obj != nil && obj.Pkg() != nil && obj.Pkg().Path()+"."+obj.Name() == heldFolderType
}

func takesHeldFolder(sig *types.Signature) bool {
	if sig == nil {
		return false
	}
	if recv := sig.Recv(); recv != nil && isHeldFolderType(recv.Type()) {
		return true
	}
	for param := range sig.Params().Variables() {
		if isHeldFolderType(param.Type()) {
			return true
		}
	}
	return false
}

var folderLock = []invariants.Invariant{{
	// A removal waits for the folders alone. A holder that asks for them again waits behind it for
	// itself, and a reclamation that asks for them stops the publication an archive waits for.
	// The same holds for a branch folder's gate: a function that takes the gate, or that receives a
	// workspace.HeldFolder value (including a callback literal), must reach nothing that takes the gate.
	// Not seen: a call through an interface or a stored function value, and a release kept in a struct.
	// A function that releases and then asks again is reported; give the second part its own function.
	Name:  "a-folder-holder-never-asks-for-folders",
	Claim: "No function that holds the folder lock, reclaims stored bodies, holds a folder gate, or receives a held folder reaches by name a function that takes that lock or gate.",
	Anchors: []invariants.Anchor{
		invariants.Decl("internal/bloblifecycle", "Folders"),
		invariants.Decl("internal/bloblifecycle", "TryReclaim"),
		invariants.Decl("internal/workspace", "HeldFolder"),
		invariants.Func("internal/workspace", "holdFolder"),
		invariants.Func("internal/workspace", "tryHoldFolder"),
	},
	Check: func(r *invariants.Run) {
		bodies := collectNamedCalls(r, "internal")
		holds, asks := map[*types.Func]bool{}, map[*types.Func]bool{}
		holdsGate, asksGate := map[*types.Func]bool{}, map[*types.Func]bool{}
		for fn := range bodies {
			switch fn.FullName() {
			case lifecyclePackage + "Folders":
				holds[fn], asks[fn] = true, true
			case lifecyclePackage + "TryReclaim":
				holds[fn] = true
			case workspacePackage + "holdFolder", workspacePackage + "tryHoldFolder":
				holdsGate[fn], asksGate[fn] = true, true
			}
		}
		bodies.spread(holds, handsOver)
		bodies.spread(asks, func(*types.Func) bool { return true })
		bodies.spread(holdsGate, handsOver)
		bodies.spread(asksGate, func(*types.Func) bool { return true })

		reported := map[token.Pos]bool{}
		reportGate := func(file *invariants.GoFile, call namedCall, owner string) {
			if reported[call.pos] {
				return
			}
			reported[call.pos] = true
			r.ReportAt(call.pos, invariants.ID{Call: "check", Finding: "violation", Key: file.Site(call.pos)},
				"%s asks for the folder gate while %s already holds it; pass the held folder value instead", call.fn.FullName(), owner)
		}

		for _, fn := range slices.SortedFunc(maps.Keys(bodies), func(a, b *types.Func) int { return cmp.Compare(a.Pos(), b.Pos()) }) {
			body := bodies[fn]
			if first := slices.IndexFunc(body.calls, func(c namedCall) bool { return holds[c.fn] }); first >= 0 {
				for _, call := range body.calls[first+1:] {
					if asks[call.fn] {
						r.ReportAt(call.pos, invariants.ID{Call: "check", Finding: "violation", Key: body.file.Site(call.pos)},
							"%s asks for the folder lock while %s holds it or reclaims; do it before or after the hold", call.fn.FullName(), fn.Name())
					}
				}
			}
			if sig, ok := fn.Type().(*types.Signature); ok && takesHeldFolder(sig) {
				for _, call := range body.calls {
					if asksGate[call.fn] {
						reportGate(body.file, call, fn.Name())
					}
				}
			} else if first := slices.IndexFunc(body.calls, func(c namedCall) bool { return holdsGate[c.fn] }); first >= 0 {
				for _, call := range body.calls[first+1:] {
					if asksGate[call.fn] {
						reportGate(body.file, call, fn.Name())
					}
				}
			}
		}

		for _, pkg := range r.TypedPackages("internal") {
			syntax := pkg.Syntax()
			for i, file := range pkg.Files {
				ast.Inspect(syntax[i], func(n ast.Node) bool {
					lit, ok := n.(*ast.FuncLit)
					if !ok || lit.Body == nil {
						return true
					}
					sig, ok := pkg.Info.TypeOf(lit).(*types.Signature)
					if !ok || !takesHeldFolder(sig) {
						return true
					}
					litBody := namedBody{file: file, info: pkg.Info}
					litBody.collect(lit.Body, false)
					for _, call := range litBody.calls {
						if asksGate[call.fn] {
							reportGate(file, call, "callback")
						}
					}
					return true
				})
			}
		}
	},
}}
