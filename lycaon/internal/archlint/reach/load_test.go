package reach

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestStripNonGenericBodiesPreservesGenerics(t *testing.T) {
	const src = `package sample

type Box[T any] struct{ v T }

func (b *Box[T]) Get() T { return b.v }

func Generic[T any](x T) T { return x }

func Plain() int {
	f := func() int { return 1 }
	return f()
}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "sample.go", src, parser.ParseComments)
	testutil.FailErr(t, "parse sample", err)
	info := newTypesInfo(true)
	tpkg := types.NewPackage("example.com/sample", "sample")
	err = types.NewChecker(&types.Config{}, fset, tpkg, info).Files([]*ast.File{file})
	testutil.FailErr(t, "typecheck sample", err)

	var lit *ast.FuncLit
	ast.Inspect(file, func(n ast.Node) bool {
		if fl, ok := n.(*ast.FuncLit); ok {
			lit = fl
		}
		return true
	})
	if lit == nil || lit.Body == nil {
		t.Fatal("expected nested FuncLit with body before stripping")
	}

	stripNonGenericBodies([]*ast.File{file}, info)

	for _, decl := range file.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		switch fd.Name.Name {
		case "Plain":
			if fd.Body != nil {
				t.Errorf("Plain body was not stripped")
			}
		case "Generic", "Get":
			if fd.Body == nil {
				t.Errorf("%s generic body was unexpectedly stripped", fd.Name.Name)
			}
		}
	}
	if lit.Body != nil {
		t.Errorf("nested FuncLit body inside Plain was not stripped")
	}
}

func TestLoadReleasesTypeGraphReferencesOnPass(t *testing.T) {
	dir, err := filepath.Abs("testdata/fixture")
	testutil.FailErr(t, "filepath.Abs", err)
	p, err := load(Config{
		Dir:          dir,
		Patterns:     []string{"./cmd/..."},
		Scope:        []string{"./..."},
		GOOS:         []string{"linux"},
		Report:       regexp.MustCompile(`^example\.com/fixture/`),
		Skip:         []*regexp.Regexp{regexp.MustCompile(`test$`)},
		Product:      []string{"./cmd/..."},
		ConfigFields: true,
	}, "linux")
	testutil.FailErr(t, "load failed", err)
	if p.embedded != nil {
		t.Errorf("pass.embedded must be nil after load returns")
	}
	if p.config.targets != nil {
		t.Errorf("pass.config.targets must be nil after load returns")
	}
	if p.config.fieldReads != nil {
		t.Errorf("pass.config.fieldReads must be nil after load returns")
	}
}

func TestLoadProgramRefusesMissingProductMains(t *testing.T) {
	dir, err := filepath.Abs("testdata/fixture")
	testutil.FailErr(t, "filepath.Abs", err)
	_, err = loadProgram(Config{
		Dir:      dir,
		Patterns: []string{"./cmd/..."},
		Product:  []string{"./store"},
	}, "linux")
	if err == nil {
		t.Fatal("loadProgram must fail when Product matches no main packages")
	}
}
