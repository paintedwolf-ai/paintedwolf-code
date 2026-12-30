package forbiddencalls

import (
	"go/ast"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var persistenceSharedDirs = []invariants.Invariant{{
	Name:  "persistence-no-shared-dir-removal-outside-pruners",
	Claim: "Only designated pruners remove trees or paths established as directories by directory operations.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/blobstore", "Store.Put"),
		invariants.Func("internal/blobstore", "Store.Maintain"),
	},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/blobstore/blobstore.go:Store.removeBlob", Reason: "removes a staged blob after release under a maintenance lease"},
		{Call: "check", Finding: "violation", Key: "internal/blobstore/blobstore.go:Store.releaseRetentionMarker", Reason: "removes the empty marker directory after releasing its last marker"},
		{Call: "check", Finding: "violation", Key: "internal/blobstore/blobstore.go:Store.hasRetentions", Reason: "removes an empty per-blob marker directory after the grace test"},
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
		dirs := directoryOperands(r, files)
		for _, f := range files {
			f.Funcs(func(fn *ast.FuncDecl) {
				r.CallsTo(f, fn.Body, invariants.ReportUse("remover used as a value, its argument cannot be checked"), func(call *ast.CallExpr, id invariants.Identity) {
					if id.Name == "Remove" && !dirs.contains(r, f, r.Argument(call, 0)) {
						return
					}
					r.ReportAt(call.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(call.Pos())}, "os.%s removes a shared directory outside designated pruners", id.Name)
				}, removeTargets...)
			})
		}
	},
}, {
	Name:    "project-tree-removal-uses-verified-plan",
	Claim:   "Only verified promotion cleanup and project storage teardown remove project trees.",
	Anchors: []invariants.Anchor{invariants.Package("internal/project")},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/project/host_data.go:RemoveDraftScratch", Reason: "explicit deletion of draft storage"},
		{Call: "check", Finding: "violation", Key: "internal/project/host_data.go:ReconcileHostStorage", Reason: "prunes storage after checking live project IDs"},
		{Call: "check", Finding: "violation", Key: "internal/project/promotion_removal.go:(*PromotionEngine).remove", Reason: "binds the inspected entries and root identity to conditional removal"},
	},
	Check: func(r *invariants.Run) {
		for _, f := range r.GoFiles(invariants.Production, "internal/project") {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}, "project tree removal outside verified cleanup")
			},
				invariants.Identity{Pkg: "os", Name: "RemoveAll"},
				invariants.Identity{Pkg: "os", Recv: "Root", Name: "RemoveAll"},
				invariants.Identity{Pkg: "github.com/lycaon/lycaon/internal/bloblifecycle", Name: "RemoveTree"},
				invariants.Identity{Pkg: "github.com/lycaon/lycaon/internal/fseffect", Name: "RemoveTreeGuarded"},
				invariants.Identity{Pkg: "github.com/lycaon/lycaon/internal/fseffect", Recv: "TreeRemoval", Name: "Remove"},
			)
		}
	},
}}

// Follow directory uses through local assignments and calls in the selected
// packages. An unclassified string parameter by itself proves neither a file
// nor a directory. A name alone cannot establish the role of the path.
type directoryPaths struct {
	known map[types.Object]bool
	edges map[types.Object][]types.Object
}

func directoryOperands(r *invariants.Run, files []*invariants.GoFile) directoryPaths {
	d := directoryPaths{map[types.Object]bool{}, map[types.Object][]types.Object{}}
	for _, f := range files {
		pkg := r.Types().Packages[f.Pkg]
		if pkg == nil {
			continue
		}
		r.CallsTo(f, f.Syntax(), invariants.AcceptUse("a directory operation taken as a value names no path"), func(call *ast.CallExpr, _ invariants.Identity) {
			if obj := pathVariable(pkg.Info, r.Argument(call, 0)); obj != nil {
				d.known[obj] = true
			}
		}, invariants.Identity{Pkg: "os", Name: "ReadDir"}, invariants.Identity{Pkg: "os", Name: "Mkdir"}, invariants.Identity{Pkg: "os", Name: "MkdirAll"})
		d.connect(r, f, pkg.Info)
	}
	var pending []types.Object
	for obj := range d.known {
		pending = append(pending, obj)
	}
	for i := 0; i < len(pending); i++ {
		for _, next := range d.edges[pending[i]] {
			if !d.known[next] {
				d.known[next] = true
				pending = append(pending, next)
			}
		}
	}
	return d
}

func pathVariable(info *types.Info, expr ast.Expr) types.Object {
	if id, ok := ast.Unparen(expr).(*ast.Ident); ok {
		if obj, ok := info.ObjectOf(id).(*types.Var); ok {
			return obj
		}
	}
	return nil
}

func (d directoryPaths) connect(r *invariants.Run, f *invariants.GoFile, info *types.Info) {
	link := func(dst types.Object, src ast.Expr) {
		if dst == nil || !types.Identical(dst.Type(), types.Typ[types.String]) {
			return
		}
		if obj := pathVariable(info, src); obj != nil {
			d.edges[obj] = append(d.edges[obj], dst)
		} else if d.contains(r, f, src) {
			d.known[dst] = true
		}
	}
	ast.Inspect(f.Syntax(), func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.AssignStmt:
			if len(node.Lhs) == len(node.Rhs) {
				for i, src := range node.Rhs {
					link(pathVariable(info, node.Lhs[i]), src)
				}
			}
		case *ast.ValueSpec:
			if len(node.Names) == len(node.Values) {
				for i, src := range node.Values {
					link(pathVariable(info, node.Names[i]), src)
				}
			}
		case *ast.CallExpr:
			if sig, ok := info.TypeOf(node.Fun).(*types.Signature); ok {
				for i, arg := range node.Args {
					if i < sig.Params().Len() {
						link(sig.Params().At(i), arg)
					}
				}
			}
		}
		return true
	})
}

func (d directoryPaths) contains(r *invariants.Run, f *invariants.GoFile, expr ast.Expr) bool {
	if call, ok := ast.Unparen(expr).(*ast.CallExpr); ok && invariants.CalleeName(call) == "Dir" {
		id := r.ResolveCall(f, call).Object
		return id.Is("path/filepath", "Dir") || id.Is("path", "Dir")
	}
	pkg := r.Types().Packages[f.Pkg]
	return pkg != nil && d.known[pathVariable(pkg.Info, expr)]
}
