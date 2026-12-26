package forbiddencalls

import (
	"go/ast"
	"go/types"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const (
	apiDir     = "internal/api"
	moduleRoot = "github.com/lycaon/lycaon/"
)

// serviceEnds protects the close of the engine: a service the API builds that
// keeps the means to end its work is only ended when product code calls it.
var serviceEnds = []invariants.Invariant{{
	Name:    "services-of-the-api-are-ended",
	Anchors: []invariants.Anchor{invariants.Func(apiDir, "NewServer"), invariants.Package("internal/workscope"), invariants.Package("internal/api/taskgroup")},
	Check: func(r *invariants.Run) {
		ended := endedTypes(r)
		built := 0
		owners := map[string]bool{}
		api := r.TypedPackage(apiDir)
		for _, file := range api.Syntax() {
			ast.Inspect(file, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				service := builtService(api.Info, call)
				if service == nil {
					return true
				}
				built++
				for _, owner := range workOwners(service, map[string]bool{}) {
					name := typeKey(owner)
					if !ended[name] && !owners[name] {
						owners[name] = true
						r.ReportAt(call.Pos(), "%s keeps the means to end its work, but no product code ends it; run the work in the server's background group or end it with the engine", name)
					}
				}
				return true
			})
		}
		r.Expect(built, "services built by internal/api")
	},
}}

var endMethods = []string{"Close", "Drain", "Shutdown", "Stop"}

// endedTypes returns the types whose end is called, or handed over, somewhere
// in product code.
func endedTypes(r *invariants.Run) map[string]bool {
	ended := map[string]bool{}
	for _, pkg := range r.TypedPackages(invariants.Source...) {
		for _, file := range pkg.Syntax() {
			ast.Inspect(file, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok || !slices.Contains(endMethods, sel.Sel.Name) {
					return true
				}
				method, ok := pkg.Info.Uses[sel.Sel].(*types.Func)
				if !ok || method.Signature().Recv() == nil {
					return true
				}
				if named := namedStruct(method.Signature().Recv().Type()); named != nil {
					ended[typeKey(named)] = true
				}
				return true
			})
		}
	}
	return ended
}

// builtService returns the service of this module that a call to a constructor
// of another package returns.
func builtService(info *types.Info, call *ast.CallExpr) *types.Named {
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok || !strings.HasPrefix(sel.Sel.Name, "New") {
		return nil
	}
	constructor, ok := info.Uses[sel.Sel].(*types.Func)
	if !ok || constructor.Signature().Recv() != nil || constructor.Signature().Results().Len() == 0 {
		return nil
	}
	return namedStruct(constructor.Signature().Results().At(0).Type())
}

// workOwners returns the types of service, itself and the parts it contains,
// that must be ended: those that hold a cancel function or a group of running
// work, and those whose own end method ends such a part.
func workOwners(service *types.Named, seen map[string]bool) []*types.Named {
	if seen[typeKey(service)] {
		return nil
	}
	seen[typeKey(service)] = true
	var owners []*types.Named
	owns := false
	for field := range service.Underlying().(*types.Struct).Fields() {
		if holdsWork(field.Type()) {
			owns = true
			continue
		}
		if _, pointer := field.Type().(*types.Pointer); pointer && field.Exported() {
			continue
		}
		if part := namedStruct(field.Type()); part != nil {
			owners = append(owners, workOwners(part, seen)...)
		}
	}
	if hasEnd(service) {
		// The service ends its parts that have no end of their own.
		owns = owns || len(owners) > 0
		owners = slices.DeleteFunc(owners, func(part *types.Named) bool { return !hasEnd(part) })
	}
	if owns {
		owners = append(owners, service)
	}
	return owners
}

func holdsWork(t types.Type) bool {
	named, ok := types.Unalias(t).(*types.Named)
	if !ok || named.Obj().Pkg() == nil {
		return false
	}
	switch typeKey(named) {
	case "context.CancelFunc", "sync.WaitGroup", moduleRoot + "internal/workscope.Group", moduleRoot + "internal/api/taskgroup.Group":
		return true
	}
	return false
}

func hasEnd(named *types.Named) bool {
	for method := range named.Methods() {
		if slices.Contains(endMethods, method.Name()) {
			return true
		}
	}
	return false
}

// namedStruct returns the struct type of this module that t is or points to.
func namedStruct(t types.Type) *types.Named {
	if pointer, ok := types.Unalias(t).(*types.Pointer); ok {
		t = pointer.Elem()
	}
	named, ok := types.Unalias(t).(*types.Named)
	if !ok || named.Obj().Pkg() == nil || !strings.HasPrefix(named.Obj().Pkg().Path(), moduleRoot) {
		return nil
	}
	if _, ok := named.Underlying().(*types.Struct); !ok {
		return nil
	}
	return named.Origin()
}

func typeKey(named *types.Named) string {
	return named.Obj().Pkg().Path() + "." + named.Obj().Name()
}
