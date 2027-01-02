package invariants

import (
	"go/ast"
	"go/types"
	"slices"
	"sync"

	"golang.org/x/tools/go/ssa"
)

var (
	sharedSSAMu sync.Mutex
	activeSSA   *sharedSSAState
)

type sharedSSAState struct {
	union   func(*Program) func(*TypedPackage) bool
	typed   *Program
	prog    *ssa.Program
	covered map[*types.Package]bool
}

// WithSharedSSA shares one SSA program across BuildSSA calls made during fn
// for the same typed program, then releases the program when fn returns.
// The SSA program is built lazily on the first BuildSSA call inside fn.
func WithSharedSSA(union func(*Program) func(*TypedPackage) bool, fn func()) {
	state := &sharedSSAState{union: union}
	sharedSSAMu.Lock()
	prev := activeSSA
	activeSSA = state
	sharedSSAMu.Unlock()
	defer func() {
		sharedSSAMu.Lock()
		activeSSA = prev
		sharedSSAMu.Unlock()
		state.typed = nil
		state.prog = nil
		state.covered = nil
	}()
	fn()
}

// BuildSSA builds the call graph's program from the typed one. Only the chosen
// packages have bodies; the others are known by what they declare.
// When a shared SSA scope is active and covers every chosen package, BuildSSA
// reuses that program instead of building a second one.
func BuildSSA(typed *Program, chosen func(*TypedPackage) bool) (*ssa.Program, []*ssa.Package) {
	sharedSSAMu.Lock()
	state := activeSSA
	sharedSSAMu.Unlock()
	if state != nil {
		if prog, built, ok := state.getOrBuild(typed, chosen); ok {
			return prog, built
		}
	}
	return buildSSAProgram(typed, chosen)
}

func (s *sharedSSAState) getOrBuild(typed *Program, chosen func(*TypedPackage) bool) (*ssa.Program, []*ssa.Package, bool) {
	sharedSSAMu.Lock()
	defer sharedSSAMu.Unlock()
	if s.prog == nil {
		base := s.union(typed)
		unionChosen := func(pkg *TypedPackage) bool {
			return (base != nil && base(pkg)) || chosen(pkg)
		}
		prog, built := buildSSAProgram(typed, unionChosen)
		covered := make(map[*types.Package]bool, len(built))
		for _, pkg := range built {
			if pkg != nil && pkg.Pkg != nil {
				covered[pkg.Pkg] = true
			}
		}
		s.typed = typed
		s.prog = prog
		s.covered = covered
	}
	if s.typed != typed {
		return nil, nil, false
	}
	var matching []*ssa.Package
	for _, path := range typed.Order {
		pkg := typed.Packages[path]
		if !chosen(pkg) {
			continue
		}
		if !s.covered[pkg.Types] {
			return nil, nil, false
		}
		matching = append(matching, s.prog.Package(pkg.Types))
	}
	return s.prog, matching, true
}

func buildSSAProgram(typed *Program, chosen func(*TypedPackage) bool) (*ssa.Program, []*ssa.Package) {
	prog := ssa.NewProgram(typed.Fset, ssa.InstantiateGenerics|ssa.BuildSerially)
	created := map[*types.Package]bool{}
	var create func(*types.Package)
	create = func(tp *types.Package) {
		if created[tp] {
			return
		}
		created[tp] = true
		for _, imp := range tp.Imports() {
			create(imp)
		}
		if pkg, ok := typed.Packages[tp.Path()]; ok && chosen(pkg) {
			files, info := ssaSyntax(pkg)
			prog.CreatePackage(tp, files, info, true)
			return
		}
		prog.CreatePackage(tp, nil, nil, true)
	}
	var built []*ssa.Package
	for _, path := range typed.Order {
		pkg := typed.Packages[path]
		if !chosen(pkg) {
			continue
		}
		create(pkg.Types)
		built = append(built, prog.Package(pkg.Types))
		// Export data reaches packages no import lists, such as the package
		// of a method called on a value another package returns.
		for _, obj := range pkg.Info.Uses {
			if obj.Pkg() != nil {
				create(obj.Pkg())
			}
		}
		for _, sel := range pkg.Info.Selections {
			if sel.Obj().Pkg() != nil {
				create(sel.Obj().Pkg())
			}
		}
	}
	prog.Build()
	return prog, built
}

// ssaSyntax is a package's syntax and type information for the SSA builder.
// The checker leaves C and every value made from it untyped, so a function that
// holds such a value is built as an external function and a package variable
// whose initializer holds one starts zero. The corpus syntax itself is not changed.
func ssaSyntax(pkg *TypedPackage) ([]*ast.File, *types.Info) {
	if !slices.ContainsFunc(pkg.Files, func(f *GoFile) bool { return f.Imports("C") }) {
		return pkg.Syntax(), pkg.Info
	}
	files := make([]*ast.File, 0, len(pkg.Files))
	for _, astFile := range pkg.Syntax() {
		file := *astFile
		file.Decls = slices.Clone(astFile.Decls)
		for i, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil && holdsUntyped(pkg.Info, fn) {
				external := *fn
				external.Body = nil
				file.Decls[i] = &external
			}
		}
		files = append(files, &file)
	}
	info := *pkg.Info
	info.InitOrder = slices.DeleteFunc(slices.Clone(info.InitOrder), func(init *types.Initializer) bool { return holdsUntyped(pkg.Info, init.Rhs) })
	return files, &info
}

// holdsUntyped reports a name in node that the checker could not resolve or type.
func holdsUntyped(info *types.Info, node ast.Node) bool {
	found := false
	ast.Inspect(node, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.SelectorExpr:
			found = found || info.Selections[n] == nil && info.Uses[n.Sel] == nil
		case *ast.Ident:
			if v, ok := info.ObjectOf(n).(*types.Var); ok && v.Type() == types.Typ[types.Invalid] {
				found = true
			}
		}
		return !found
	})
	return found
}
