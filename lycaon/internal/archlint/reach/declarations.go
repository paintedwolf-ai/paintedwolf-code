package reach

import (
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/archlint"
)

// KindUnusedDecl marks a package-level constant, variable or type that no
// reached function and no other live declaration names.
const KindUnusedDecl = "unused-declaration"

// collectDeclarations records package-level constants, variables and types of
// reported packages along with which declarations each function and declaration
// references. A declaration does not keep itself alive.
func collectDeclarations(cfg Config, fset *token.FileSet, files []*ast.File, info *types.Info, reported bool, out *loadedProgram) {
	for _, file := range files {
		generated := ast.IsGenerated(file)
		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok {
				uses := collectDeclUses(info, fn, nil)
				if len(uses) == 0 {
					continue
				}
				if generated {
					for _, key := range uses {
						out.rootDeclUses[key] = true
					}
					continue
				}
				pos := fset.Position(fn.Name.Pos())
				out.funcDeclUses[pos] = append(out.funcDeclUses[pos], uses...)
				continue
			}
			gd, ok := decl.(*ast.GenDecl)
			if !ok {
				continue
			}
			collectGenDecl(cfg, fset, gd, info, reported, generated, out)
		}
	}
}

func collectGenDecl(cfg Config, fset *token.FileSet, decl *ast.GenDecl, info *types.Info, reported, generated bool, out *loadedProgram) {
	iotaBlock := decl.Tok == token.CONST && countsWithIota(info, decl)
	for _, spec := range decl.Specs {
		names := specNames(spec)
		self := make(map[string]bool, len(names))
		for _, name := range names {
			obj := info.Defs[name]
			if name.Name == "_" || !packageLevel(obj) {
				continue
			}
			key := declKey(obj)
			self[key] = true
			if !reported || generated || iotaBlock {
				continue
			}
			pos := fset.Position(name.Pos())
			if !strings.HasPrefix(pos.Filename, cfg.Dir+string(filepath.Separator)) {
				continue
			}
			out.declared[key] = archlint.Finding{
				Kind: KindUnusedDecl, Key: key, Pos: relPos(cfg.Dir, pos),
				Message: "nothing outside tests uses " + key,
			}
		}
		uses := collectDeclUses(info, spec, self)
		if len(uses) == 0 {
			continue
		}
		if generated || len(self) == 0 {
			for _, key := range uses {
				out.rootDeclUses[key] = true
			}
			continue
		}
		for owner := range self {
			out.declDeps[owner] = append(out.declDeps[owner], uses...)
		}
	}
}

func specNames(spec ast.Spec) []*ast.Ident {
	switch s := spec.(type) {
	case *ast.TypeSpec:
		return []*ast.Ident{s.Name}
	case *ast.ValueSpec:
		return s.Names
	default:
		return nil
	}
}

func collectDeclUses(info *types.Info, node ast.Node, exclude map[string]bool) []string {
	var out []string
	seen := map[string]bool{}
	ast.Inspect(node, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		obj := info.Uses[id]
		if !packageLevel(obj) {
			return true
		}
		key := declKey(obj)
		if exclude[key] || seen[key] {
			return true
		}
		seen[key] = true
		out = append(out, key)
		return true
	})
	return out
}

// resolveUsedDeclarations marks every package-level declaration reachable from
// reached functions, generated code, or blank-identifier assertions, following
// declaration-to-declaration references.
func resolveUsedDeclarations(loaded *loadedProgram, reached map[token.Position]bool, p *pass) {
	for key, f := range loaded.declared {
		p.declared[key] = f
	}
	var queue []string
	mark := func(key string) {
		if p.used[key] {
			return
		}
		p.used[key] = true
		queue = append(queue, key)
	}
	for key := range loaded.rootDeclUses {
		mark(key)
	}
	for pos, uses := range loaded.funcDeclUses {
		if !reached[pos] {
			continue
		}
		for _, key := range uses {
			mark(key)
		}
	}
	for len(queue) > 0 {
		key := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		for _, dep := range loaded.declDeps[key] {
			mark(dep)
		}
	}
}

func countsWithIota(info *types.Info, decl *ast.GenDecl) bool {
	found := false
	ast.Inspect(decl, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && info.Uses[id] == types.Universe.Lookup("iota") {
			found = true
		}
		return !found
	})
	return found
}

func packageLevel(obj types.Object) bool {
	return obj != nil && obj.Pkg() != nil && obj.Parent() == obj.Pkg().Scope()
}

func declKey(obj types.Object) string { return obj.Pkg().Path() + "." + obj.Name() }

// unusedDeclarations reports a declaration no GOOS uses.
func unusedDeclarations(passes []*pass) []archlint.Finding {
	found := map[string]archlint.Finding{}
	for _, p := range passes {
		for key, f := range p.declared {
			found[key] = f
		}
	}
	for _, p := range passes {
		for key := range p.used {
			delete(found, key)
		}
	}
	out := make([]archlint.Finding, 0, len(found))
	for _, f := range found {
		out = append(out, f)
	}
	return out
}
