package reach

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"strings"

	"github.com/lycaon/lycaon/internal/archlint"

	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/ssa"
)

type sourceFunc struct {
	fn        *types.Func
	key       string
	emptyBody bool
}

type loadedProgram struct {
	prog           *ssa.Program
	roots          []*ssa.Function
	productRoots   []*ssa.Function
	sources        []sourceFunc
	interfaces     map[*types.Package][]*types.Interface
	repoInterfaces []*types.Interface
	pkgStructs     map[*types.Package][]*types.Named
	embedded       map[types.Object]string
	declared       map[string]archlint.Finding
	rootDeclUses   map[string]bool
	funcDeclUses   map[token.Position][]string
	declDeps       map[string][]string
}

type pkgImporter map[string]*types.Package

func (m pkgImporter) Import(path string) (*types.Package, error) {
	if path == "unsafe" {
		return types.Unsafe, nil
	}
	if pkg, ok := m[path]; ok {
		return pkg, nil
	}
	return nil, fmt.Errorf("missing imported package %q", path)
}

// loadProgram loads package metadata without syntax or types, then parses,
// type-checks, and builds SSA bottom-up one package at a time so ASTs and
// types.Info maps for the entire dependency graph are never resident at once.
// Functions in named join the roots.
func loadProgram(cfg Config, goos string, named namedFuncs) (*loadedProgram, error) {
	lc := &packages.Config{
		Dir: cfg.Dir,
		Env: append(os.Environ(), "GOOS="+goos),
		Mode: packages.NeedName |
			packages.NeedFiles |
			packages.NeedCompiledGoFiles |
			packages.NeedImports |
			packages.NeedDeps |
			packages.NeedTypesSizes |
			packages.NeedModule,
	}
	if len(cfg.Tags) > 0 {
		lc.BuildFlags = []string{"-tags=" + strings.Join(cfg.Tags, ",")}
	}
	initial, err := packages.Load(lc, append(append([]string(nil), cfg.Patterns...), cfg.Scope...)...)
	if err != nil {
		return nil, err
	}
	if packages.PrintErrors(initial) > 0 {
		return nil, fmt.Errorf("packages contain errors")
	}
	rootPaths, err := mainPaths(lc, cfg.Patterns)
	if err != nil {
		return nil, err
	}
	var productPaths map[string]bool
	if len(cfg.Product) > 0 {
		productPaths, err = mainPaths(lc, cfg.Product)
		if err != nil {
			return nil, err
		}
	}

	var rootPkgs, productPkgs []*packages.Package
	seenInit := map[string]bool{}
	for _, p := range initial {
		if seenInit[p.PkgPath] {
			continue
		}
		seenInit[p.PkgPath] = true
		if p.Name == "main" {
			if rootPaths[p.PkgPath] {
				rootPkgs = append(rootPkgs, p)
			}
			if productPaths[p.PkgPath] {
				productPkgs = append(productPkgs, p)
			}
		}
	}
	if len(rootPkgs) == 0 {
		return nil, fmt.Errorf("no main packages in %v", cfg.Patterns)
	}
	if len(cfg.Product) > 0 && len(productPkgs) == 0 {
		return nil, fmt.Errorf("no product main packages in %v", cfg.Product)
	}

	buildRoots := append(append([]*packages.Package(nil), rootPkgs...), productPkgs...)
	for _, p := range initial {
		if named.packages[p.PkgPath] && cfg.reported(p.PkgPath) {
			buildRoots = append(buildRoots, p)
		}
	}
	buildSet := collectClosure(buildRoots)
	var orderRoots []*packages.Package
	orderRoots = append(orderRoots, rootPkgs...)
	orderRoots = append(orderRoots, productPkgs...)
	for _, p := range initial {
		if cfg.reported(p.PkgPath) {
			orderRoots = append(orderRoots, p)
		}
	}
	order := postOrder(orderRoots)

	fset := token.NewFileSet()
	prog := ssa.NewProgram(fset, ssa.InstantiateGenerics)
	prog.CreatePackage(types.Unsafe, nil, nil, true)
	out := &loadedProgram{
		prog:         prog,
		interfaces:   map[*types.Package][]*types.Interface{},
		pkgStructs:   map[*types.Package][]*types.Named{},
		embedded:     map[types.Object]string{},
		declared:     map[string]archlint.Finding{},
		rootDeclUses: map[string]bool{},
		funcDeclUses: map[token.Position][]string{},
		declDeps:     map[string][]string{},
	}

	typed := map[string]*types.Package{"unsafe": types.Unsafe}
	ssaPkgs := map[string]*ssa.Package{}
	for _, p := range order {
		if p.PkgPath == "unsafe" {
			continue
		}
		inBuild := buildSet[p.PkgPath]
		reported := cfg.reported(p.PkgPath)
		files, err := parsePackageFiles(fset, p.CompiledGoFiles, reported)
		if err != nil {
			return nil, err
		}
		tpkg := types.NewPackage(p.PkgPath, p.Name)
		imp := make(pkgImporter, len(p.Imports))
		for importPath, dep := range p.Imports {
			if depPkg, ok := typed[dep.PkgPath]; ok {
				imp[importPath] = depPkg
			}
		}
		tc := &types.Config{
			Importer:         imp,
			Sizes:            p.TypesSizes,
			IgnoreFuncBodies: !inBuild && !reported,
		}
		if p.Module != nil && p.Module.GoVersion != "" {
			tc.GoVersion = "go" + p.Module.GoVersion
		}
		info := newTypesInfo(inBuild, reported)
		if err := types.NewChecker(tc, fset, tpkg, info).Files(files); err != nil {
			return nil, fmt.Errorf("%s: %w", p.PkgPath, err)
		}
		typed[p.PkgPath] = tpkg

		if inBuild {
			if err := collectEmbeddedStrings(fset, files, info, out.embedded); err != nil {
				return nil, fmt.Errorf("%s: %w", p.PkgPath, err)
			}
		}
		if reported {
			collectReported(tpkg, files, info, out)
		}
		if inBuild || reported {
			collectDeclarations(cfg, fset, files, info, reported, out)
		}
		if inBuild {
			ssaPkg := prog.CreatePackage(tpkg, files, info, true)
			ssaPkg.Build()
			ssaPkgs[p.PkgPath] = ssaPkg
			stripNonGenericBodies(files, info)
		}
	}

	for _, p := range rootPkgs {
		if sp := ssaPkgs[p.PkgPath]; sp != nil {
			out.roots = append(out.roots, sp.Func("init"), sp.Func("main"))
		}
	}
	for _, s := range out.sources {
		// Only instantiations of a generic function can be analyzed.
		if sig := s.fn.Signature(); !named.has(s.fn) || sig.TypeParams().Len() > 0 || sig.RecvTypeParams().Len() > 0 {
			continue
		}
		if fn := prog.FuncValue(s.fn); fn != nil {
			out.roots = append(out.roots, fn)
		}
	}
	for _, p := range productPkgs {
		if sp := ssaPkgs[p.PkgPath]; sp != nil {
			out.productRoots = append(out.productRoots, sp.Func("init"), sp.Func("main"))
		}
	}
	return out, nil
}

func collectClosure(roots []*packages.Package) map[string]bool {
	seen := map[string]bool{}
	var walk func(p *packages.Package)
	walk = func(p *packages.Package) {
		if p == nil || seen[p.PkgPath] {
			return
		}
		seen[p.PkgPath] = true
		for _, dep := range p.Imports {
			walk(dep)
		}
	}
	for _, r := range roots {
		walk(r)
	}
	return seen
}

func postOrder(roots []*packages.Package) []*packages.Package {
	seen := map[string]bool{}
	var order []*packages.Package
	var walk func(p *packages.Package)
	walk = func(p *packages.Package) {
		if p == nil || seen[p.PkgPath] {
			return
		}
		seen[p.PkgPath] = true
		for _, dep := range p.Imports {
			walk(dep)
		}
		order = append(order, p)
	}
	for _, r := range roots {
		walk(r)
	}
	return order
}

var embedDirective = []byte("//go:embed ")

func parsePackageFiles(fset *token.FileSet, filenames []string, keepComments bool) ([]*ast.File, error) {
	files := make([]*ast.File, 0, len(filenames))
	for _, filename := range filenames {
		src, err := os.ReadFile(filename) // #nosec G304 -- file path from go list CompiledGoFiles
		if err != nil {
			return nil, err
		}
		mode := parser.Mode(0)
		if keepComments || bytes.Contains(src, embedDirective) {
			mode = parser.ParseComments
		}
		file, err := parser.ParseFile(fset, filename, src, mode)
		if err != nil {
			return nil, err
		}
		files = append(files, file)
	}
	return files, nil
}

func newTypesInfo(full, reported bool) *types.Info {
	if !full {
		info := &types.Info{
			Defs: make(map[*ast.Ident]types.Object),
		}
		if reported {
			info.Uses = make(map[*ast.Ident]types.Object)
		}
		return info
	}
	return &types.Info{
		Types:        make(map[ast.Expr]types.TypeAndValue),
		Defs:         make(map[*ast.Ident]types.Object),
		Uses:         make(map[*ast.Ident]types.Object),
		Implicits:    make(map[ast.Node]types.Object),
		Instances:    make(map[*ast.Ident]types.Instance),
		Scopes:       make(map[ast.Node]*types.Scope),
		Selections:   make(map[*ast.SelectorExpr]*types.Selection),
		FileVersions: make(map[*ast.File]string),
	}
}

func collectReported(tpkg *types.Package, files []*ast.File, info *types.Info, out *loadedProgram) {
	scope := tpkg.Scope()
	for _, name := range scope.Names() {
		tn, ok := scope.Lookup(name).(*types.TypeName)
		if !ok {
			continue
		}
		if types.IsInterface(tn.Type()) {
			iface := tn.Type().Underlying().(*types.Interface)
			out.interfaces[tpkg] = append(out.interfaces[tpkg], iface)
			if iface.NumMethods() >= 2 {
				out.repoInterfaces = append(out.repoInterfaces, iface)
			}
		} else if named, ok := tn.Type().(*types.Named); ok {
			if _, isStruct := named.Underlying().(*types.Struct); isStruct {
				out.pkgStructs[tpkg] = append(out.pkgStructs[tpkg], named)
			}
		}
	}
	inits := 0
	for _, file := range files {
		generated := ast.IsGenerated(file)
		for _, decl := range file.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			isInit := fd.Recv == nil && fd.Name.Name == "init"
			if isInit {
				inits++
			}
			// A generated file is judged through its generator, which is itself
			// a command reach checks.
			if generated {
				continue
			}
			fnObj, ok := info.Defs[fd.Name].(*types.Func)
			if !ok {
				continue
			}
			name := prettyFuncName(fnObj)
			if isInit {
				name = fmt.Sprintf("init#%d", inits)
			}
			out.sources = append(out.sources, sourceFunc{
				fn:        fnObj,
				key:       tpkg.Path() + "." + name,
				emptyBody: fd.Body != nil && len(fd.Body.List) == 0,
			})
		}
	}
}

// stripNonGenericBodies clears AST bodies that ssa.Function.syntax retains
// after SSA construction. Generic origins still need their syntax for lazy
// instantiation, so their bodies are preserved.
func stripNonGenericBodies(files []*ast.File, info *types.Info) {
	for _, file := range files {
		file.Comments = nil
		file.Doc = nil
		for _, decl := range file.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			fnObj, ok := info.Defs[fd.Name].(*types.Func)
			if !ok {
				continue
			}
			sig := fnObj.Signature()
			if sig.TypeParams().Len() > 0 || sig.RecvTypeParams().Len() > 0 {
				continue
			}
			var lits []*ast.FuncLit
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				if lit, ok := n.(*ast.FuncLit); ok {
					lits = append(lits, lit)
				}
				return true
			})
			for _, lit := range lits {
				lit.Body = nil
			}
			fd.Body = nil
		}
	}
}
