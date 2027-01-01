package reach

import (
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/tools/go/packages"
)

// namedFuncs holds the functions that files of the unloaded platforms name.
// Those files are parsed, not type-checked, so a method is known by its name
// within the packages a file sees.
type namedFuncs struct {
	funcs    map[string]bool // "import/path.Name"
	methods  map[string]bool // "import/path.Name"
	packages map[string]bool
}

func (n namedFuncs) has(fn *types.Func) bool {
	key := fn.Pkg().Path() + "." + fn.Name()
	if fn.Signature().Recv() != nil {
		return n.methods[key]
	}
	return n.funcs[key]
}

// namedByUnloaded reads the files that only an unloaded platform compiles.
func namedByUnloaded(cfg Config) (namedFuncs, error) {
	named := namedFuncs{funcs: map[string]bool{}, methods: map[string]bool{}, packages: map[string]bool{}}
	for _, goos := range cfg.Unloaded {
		pkgs, err := packages.Load(&packages.Config{
			Dir:        cfg.Dir,
			Env:        append(os.Environ(), "GOOS="+goos, "CGO_ENABLED=1"),
			BuildFlags: []string{"-tags=" + strings.Join(cfg.Tags, ",")},
			Mode:       packages.NeedName | packages.NeedFiles | packages.NeedImports,
		}, append(append([]string(nil), cfg.Patterns...), cfg.Scope...)...)
		if err != nil {
			return named, fmt.Errorf("reach: GOOS=%s: %w", goos, err)
		}
		for _, p := range pkgs {
			if !cfg.reported(p.PkgPath) {
				continue
			}
			for _, filename := range p.GoFiles {
				loaded, err := cfg.loads(filename)
				if err != nil {
					return named, err
				}
				if loaded {
					continue
				}
				file, err := parser.ParseFile(token.NewFileSet(), filename, nil, 0)
				if err != nil {
					return named, err
				}
				named.add(p, file)
			}
		}
	}
	return named, nil
}

// loads reports whether a platform this run type-checks compiles the file.
func (cfg Config) loads(filename string) (bool, error) {
	for _, goos := range cfg.GOOS {
		target := build.Default
		target.GOOS, target.BuildTags = goos, cfg.Tags
		target.CgoEnabled = build.Default.CgoEnabled && goos == build.Default.GOOS
		ok, err := target.MatchFile(filepath.Split(filename))
		if ok || err != nil {
			return ok, err
		}
	}
	return false, nil
}

func (n namedFuncs) add(p *packages.Package, file *ast.File) {
	imports := map[string]string{}
	seen := []string{p.PkgPath}
	for _, spec := range file.Imports {
		importPath, err := strconv.Unquote(spec.Path.Value)
		dep := p.Imports[importPath]
		if err != nil || dep == nil {
			continue
		}
		name := dep.Name
		if spec.Name != nil {
			name = spec.Name.Name
		}
		imports[name] = dep.PkgPath
		seen = append(seen, dep.PkgPath)
	}
	nameFunc := func(pkgPath, name string) {
		n.funcs[pkgPath+"."+name] = true
		n.packages[pkgPath] = true
	}
	var visit func(ast.Node) bool
	visit = func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.FuncDecl:
			// The declared name is not a use of it.
			if node.Body != nil {
				ast.Inspect(node.Body, visit)
			}
			return false
		case *ast.KeyValueExpr:
			if _, field := node.Key.(*ast.Ident); field {
				ast.Inspect(node.Value, visit)
				return false
			}
		case *ast.SelectorExpr:
			if x, ok := node.X.(*ast.Ident); ok && x.Obj == nil && imports[x.Name] != "" {
				nameFunc(imports[x.Name], node.Sel.Name)
				return false
			}
			for _, pkgPath := range seen {
				n.methods[pkgPath+"."+node.Sel.Name] = true
			}
			ast.Inspect(node.X, visit)
			return false
		case *ast.Ident:
			if node.Obj == nil || node.Obj.Kind == ast.Fun {
				nameFunc(p.PkgPath, node.Name)
			}
		}
		return true
	}
	ast.Inspect(file, visit)
}
