// Package hostfactsdoc generates the deterministic docs/generated/host-facts.md
// reference from resolved OAR and Reader declarations, typed production
// bindings, compiled Go source symbols, and parsed shipped consumers.
package hostfactsdoc

import (
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const moduleImportPrefix = "github.com/lycaon/lycaon/"

// ResolvedSymbol is a verified Go declaration in the repository.
type ResolvedSymbol struct {
	Symbol   string // package-relative symbol, e.g. internal/oar.CounterStore
	RepoPath string // stable repo-relative path, e.g. lycaon/internal/oar/counters.go
}

// SymbolResolver verifies Go source symbols against compiled non-test files
// under moduleRoot and caches parsed package indices.
type SymbolResolver struct {
	moduleRoot string
	cache      map[string]map[string]string
}

// NewSymbolResolver returns a SymbolResolver rooted at moduleRoot (the lycaon module directory).
func NewSymbolResolver(moduleRoot string) *SymbolResolver {
	return &SymbolResolver{
		moduleRoot: moduleRoot,
		cache:      make(map[string]map[string]string),
	}
}

// Resolve checks that symbol resolves to a declared function, method, type,
// variable, or constant in a non-test Go file under moduleRoot.
func (r *SymbolResolver) Resolve(symbol string) (ResolvedSymbol, error) {
	symbol = strings.TrimSpace(symbol)
	if !strings.HasPrefix(symbol, moduleImportPrefix) {
		return ResolvedSymbol{}, fmt.Errorf("host-facts symbol %q must start with %q", symbol, moduleImportPrefix)
	}
	trimmed := strings.TrimPrefix(symbol, moduleImportPrefix)
	pkgRel, member, err := splitPackageAndSymbol(trimmed)
	if err != nil {
		return ResolvedSymbol{}, fmt.Errorf("host-facts symbol %q: %w", symbol, err)
	}
	index, err := r.packageIndex(pkgRel)
	if err != nil {
		return ResolvedSymbol{}, fmt.Errorf("host-facts symbol %q: %w", symbol, err)
	}
	file, ok := index[member]
	if !ok {
		return ResolvedSymbol{}, fmt.Errorf("host-facts symbol %q not found in compiled package %s", symbol, pkgRel)
	}
	return ResolvedSymbol{
		Symbol:   pkgRel + "." + member,
		RepoPath: "lycaon/" + filepath.ToSlash(filepath.Join(pkgRel, file)),
	}, nil
}

func splitPackageAndSymbol(trimmed string) (pkgRel, member string, err error) {
	slash := strings.LastIndexByte(trimmed, '/')
	tail := trimmed
	prefix := ""
	if slash >= 0 {
		prefix = trimmed[:slash+1]
		tail = trimmed[slash+1:]
	}
	dot := strings.IndexByte(tail, '.')
	if dot <= 0 || dot == len(tail)-1 {
		return "", "", fmt.Errorf("expected <pkg>.<symbol>, got %q", trimmed)
	}
	return prefix + tail[:dot], tail[dot+1:], nil
}

func (r *SymbolResolver) packageIndex(pkgRel string) (map[string]string, error) {
	if idx, ok := r.cache[pkgRel]; ok {
		return idx, nil
	}
	dir := filepath.Join(r.moduleRoot, filepath.FromSlash(pkgRel))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read package dir %s: %w", pkgRel, err)
	}
	var goFiles []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		matched, err := matchesAnyShippedOS(dir, name)
		if err != nil {
			return nil, fmt.Errorf("match %s/%s: %w", pkgRel, name, err)
		}
		if !matched {
			continue
		}
		goFiles = append(goFiles, name)
	}
	sort.Strings(goFiles)

	fset := token.NewFileSet()
	idx := make(map[string]string)
	for _, name := range goFiles {
		filePath := filepath.Join(dir, name)
		parsed, err := parser.ParseFile(fset, filePath, nil, 0)
		if err != nil {
			return nil, fmt.Errorf("parse %s/%s: %w", pkgRel, name, err)
		}
		recordFileDecls(idx, name, parsed)
	}
	r.cache[pkgRel] = idx
	return idx, nil
}

func recordFileDecls(idx map[string]string, fileName string, f *ast.File) {
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Name == nil {
				continue
			}
			if d.Recv == nil || len(d.Recv.List) == 0 {
				setFirst(idx, d.Name.Name, fileName)
				continue
			}
			recvName := receiverTypeName(d.Recv.List[0].Type)
			if recvName != "" {
				setFirst(idx, recvName+"."+d.Name.Name, fileName)
				setFirst(idx, "(*"+recvName+")."+d.Name.Name, fileName)
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					if s.Name != nil {
						setFirst(idx, s.Name.Name, fileName)
					}
				case *ast.ValueSpec:
					for _, ident := range s.Names {
						if ident != nil {
							setFirst(idx, ident.Name, fileName)
						}
					}
				}
			}
		}
	}
}

func receiverTypeName(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.StarExpr:
		return receiverTypeName(t.X)
	case *ast.IndexExpr:
		return receiverTypeName(t.X)
	case *ast.IndexListExpr:
		return receiverTypeName(t.X)
	default:
		return ""
	}
}

func setFirst(idx map[string]string, key, val string) {
	if _, exists := idx[key]; !exists {
		idx[key] = val
	}
}

var shippedBuildTargets = []struct {
	goos   string
	goarch string
}{
	{goos: "linux", goarch: "amd64"},
	{goos: "linux", goarch: "arm64"},
	{goos: "darwin", goarch: "amd64"},
	{goos: "darwin", goarch: "arm64"},
	{goos: "windows", goarch: "amd64"},
	{goos: "windows", goarch: "arm64"},
}

func matchesAnyShippedOS(dir, name string) (bool, error) {
	for _, target := range shippedBuildTargets {
		ctx := build.Default
		ctx.GOOS = target.goos
		ctx.GOARCH = target.goarch
		ctx.CgoEnabled = true
		ctx.BuildTags = nil
		ctx.ToolTags = nil
		matched, err := ctx.MatchFile(dir, name)
		if err != nil {
			return false, err
		}
		if matched {
			return true, nil
		}
	}
	return false, nil
}
