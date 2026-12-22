package forbiddencalls

import (
	"go/ast"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var persistenceSharedDirs = []invariants.Invariant{{
	// No code under the data root removes a shared directory outside the
	// designated pruners (GB10 I7, first case GB03-F1 / #2924).
	Name: "persistence-no-shared-dir-removal-outside-pruners",
	Claim:   "No code under the data root removes a shared directory outside the designated pruners.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/blobstore", "Store.Put"),
		invariants.Func("internal/blobstore", "Store.Maintain"),
	},
	Exempt: []invariants.Exemption{
		{Key: "internal/blobstore/blobstore.go:removeBlob", Reason: "removes a staged blob after release under a maintenance lease"},
		{Key: "internal/blobstore/blobstore.go:releaseRetentionMarker", Reason: "removes the empty marker directory after releasing its last marker"},
		{Key: "internal/blobstore/blobstore.go:hasRetentions", Reason: "removes an empty per-blob marker directory after the grace test"},
		{Key: "internal/bloblifecycle/remove.go:RemoveTree", Reason: "the lifecycle boundary checks the subtree before removal"},
	},
	Check: func(r *invariants.Run) {
		files := r.GoFiles(invariants.Production,
			"internal/blobstore",
			"internal/contentblob",
			"internal/blobcache",
			"internal/bloblifecycle",
		)
		removeTargets := []invariants.Identity{
			{Pkg: "os", Name: "Remove"},
			{Pkg: "os", Name: "RemoveAll"},
		}
		for _, f := range files {
			f.Funcs(func(fn *ast.FuncDecl) {
				dirs := directoryOperands(r, f, fn)
				r.CallsTo(f, fn.Body, invariants.ReportUse("remover used as a value, its argument cannot be checked"), func(call *ast.CallExpr, id invariants.Identity) {
					if id.Name == "Remove" && !isSharedDirArg(r, f, r.Argument(call, 0), dirs) {
						return
					}
					r.ReportAt(call.Pos(), f.Site(call.Pos()), "os.%s removes a shared directory outside designated pruners", id.Name)
				}, removeTargets...)
			})
		}
	},
}}

// Directory operations establish the role of a local path even when it
// has no conventional directory name. Use the declaration to avoid shadows.
func directoryOperands(r *invariants.Run, f *invariants.GoFile, fn *ast.FuncDecl) map[types.Object]bool {
	dirs := map[types.Object]bool{}
	pkg := r.Types().Packages[f.Pkg]
	if pkg == nil {
		return dirs
	}
	r.CallsTo(f, fn.Body, invariants.AcceptUse("a directory reader value names no path"), func(call *ast.CallExpr, _ invariants.Identity) {
		if id, ok := ast.Unparen(r.Argument(call, 0)).(*ast.Ident); ok {
			if obj := pkg.Info.ObjectOf(id); obj != nil {
				dirs[obj] = true
			}
		}
	}, invariants.Identity{Pkg: "os", Name: "ReadDir"}, invariants.Identity{Pkg: "os", Name: "MkdirAll"})
	return dirs
}

func isSharedDirArg(r *invariants.Run, f *invariants.GoFile, expr ast.Expr, dirs map[types.Object]bool) bool {
	switch e := ast.Unparen(expr).(type) {
	case *ast.CallExpr:
		id := r.ResolveCall(f, e).Object
		return id.Is("path/filepath", "Dir") || id.Is("path", "Dir")
	case *ast.Ident:
		if pkg := r.Types().Packages[f.Pkg]; pkg != nil && dirs[pkg.Info.ObjectOf(e)] {
			return true
		}
		// Directory parameters need not be read before removal.
		return e.Name == "stagingDir" || e.Name == "stageDir" || e.Name == "dir"
	}
	return false
}
