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

const lifecyclePackage = "github.com/lycaon/lycaon/internal/bloblifecycle."

// namedCall is one function that a body names, called or passed on.
type namedCall struct {
	fn  *types.Func
	pos token.Pos
}

// namedCalls holds what every function below dirs names, in source order. A call through an
// interface or a stored function value names no body.
type namedCalls map[*types.Func]struct {
	file  *invariants.GoFile
	calls []namedCall
}

func collectNamedCalls(r *invariants.Run, dirs ...string) namedCalls {
	out := namedCalls{}
	for _, pkg := range r.TypedPackages(dirs...) {
		syntax := pkg.Syntax()
		for i, file := range pkg.Files {
			for _, decl := range syntax[i].Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				declared, ok := pkg.Info.Defs[fn.Name].(*types.Func)
				if !ok {
					continue
				}
				entry := out[declared]
				entry.file = file
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					if ident, ok := n.(*ast.Ident); ok {
						if used, ok := pkg.Info.Uses[ident].(*types.Func); ok {
							entry.calls = append(entry.calls, namedCall{used.Origin(), ident.Pos()})
						}
					}
					return true
				})
				out[declared] = entry
			}
		}
	}
	return out
}

// spread adds to set every function that names one of its members and that also holds.
func (n namedCalls) spread(set map[*types.Func]bool, also func(*types.Func) bool) {
	for grown := true; grown; {
		grown = false
		for fn, body := range n {
			if !set[fn] && also(fn) && slices.ContainsFunc(body.calls, func(c namedCall) bool { return set[c.fn] }) {
				set[fn], grown = true, true
			}
		}
	}
}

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

var folderLock = []invariants.Invariant{{
	// A removal waits for the folders alone. A holder that asks for them again waits behind it for
	// itself, and a reclamation that asks for them stops the publication an archive waits for.
	// Not seen: a call through an interface or a stored function value, and a release kept in a struct.
	// A function that releases and then asks again is reported; give the second part its own function.
	Name:  "a-folder-holder-never-asks-for-folders",
	Claim: "No function that holds the folder lock, or reclaims stored bodies, reaches by name a function that takes the folder lock.",
	Anchors: []invariants.Anchor{
		invariants.Decl("internal/bloblifecycle", "Folders"),
		invariants.Decl("internal/bloblifecycle", "TryReclaim"),
	},
	Check: func(r *invariants.Run) {
		bodies := collectNamedCalls(r, "internal")
		holds, asks := map[*types.Func]bool{}, map[*types.Func]bool{}
		for fn := range bodies {
			switch fn.FullName() {
			case lifecyclePackage + "Folders":
				holds[fn], asks[fn] = true, true
			case lifecyclePackage + "TryReclaim":
				holds[fn] = true
			}
		}
		bodies.spread(holds, handsOver)
		bodies.spread(asks, func(*types.Func) bool { return true })
		for _, fn := range slices.SortedFunc(maps.Keys(bodies), func(a, b *types.Func) int { return cmp.Compare(a.Pos(), b.Pos()) }) {
			body := bodies[fn]
			first := slices.IndexFunc(body.calls, func(c namedCall) bool { return holds[c.fn] })
			if first < 0 {
				continue
			}
			for _, call := range body.calls[first+1:] {
				if asks[call.fn] {
					r.ReportAt(call.pos, invariants.ID{Call: "check", Finding: "violation", Key: body.file.Site(call.pos)},
						"%s asks for the folder lock while %s holds it or reclaims; do it before or after the hold", call.fn.FullName(), fn.Name())
				}
			}
		}
	},
}}
