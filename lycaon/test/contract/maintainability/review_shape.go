package maintainability

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/scanner"
	"go/token"
	"path"
	"slices"
	"strconv"
	"strings"
)

// typeShape fingerprints declarations and method signatures, excluding bodies and comments.
func typeShape(tree *workingTree, inv *inventory, id string) (string, error) {
	_, name, ok := strings.Cut(id[strings.LastIndex(id, "/")+1:], ".")
	if !ok {
		return "", fmt.Errorf("invalid Go artifact %s", id)
	}
	var declarations []string
	for _, file := range inv.sources[id] {
		raw, err := tree.read(file)
		if err != nil {
			return "", fmt.Errorf("read shape source: %w", err)
		}
		fset := token.NewFileSet()
		parsed, err := parser.ParseFile(fset, file, raw, parser.SkipObjectResolution)
		if err != nil {
			return "", fmt.Errorf("parse shape source: %w", err)
		}
		importCtx := parseShapeImports(parsed)
		for _, declaration := range parsed.Decls {
			switch decl := declaration.(type) {
			case *ast.GenDecl:
				for _, spec := range decl.Specs {
					named, ok := spec.(*ast.TypeSpec)
					if ok && named.Name.Name == name {
						extra := importCtx.rewriteAndContext(named)
						value, err := shapeText(fset, named)
						if err != nil {
							return "", err
						}
						entry := "type:" + value
						if extra != "" {
							entry += "\nimports:" + extra
						}
						declarations = append(declarations, entry)
					}
				}
			case *ast.FuncDecl:
				if decl.Recv != nil && receiverName(decl.Recv.List[0].Type) == name {
					extra := importCtx.rewriteAndContext(decl.Recv.List[0].Type, decl.Type)
					value, err := shapeText(fset, decl.Type)
					if err != nil {
						return "", err
					}
					receiver, err := shapeText(fset, decl.Recv.List[0].Type)
					if err != nil {
						return "", err
					}
					entry := receiver + ":" + decl.Name.Name + ":" + value
					if extra != "" {
						entry += "\nimports:" + extra
					}
					declarations = append(declarations, entry)
				}
			}
		}
	}
	if len(declarations) == 0 {
		return "", fmt.Errorf("artifact %s has no Go declarations", id)
	}
	slices.Sort(declarations)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(slices.Compact(declarations), "\n")))), nil
}

func shapeText(fset *token.FileSet, node ast.Node) (string, error) {
	var out bytes.Buffer
	if err := printer.Fprint(&out, fset, node); err != nil {
		return "", fmt.Errorf("format Go shape: %w", err)
	}
	var scan scanner.Scanner
	positions := token.NewFileSet()
	scan.Init(positions.AddFile("", -1, out.Len()), out.Bytes(), nil, 0)
	var tokens []string
	for {
		_, kind, literal := scan.Scan()
		if kind == token.EOF {
			break
		}
		if kind == token.SEMICOLON {
			continue
		}
		tokens = append(tokens, kind.String(), literal)
	}
	raw, err := json.Marshal(tokens)
	return string(raw), err
}

type shapeImportContext struct {
	byName    map[string]string
	unaliased []string
	dot       []string
}

// Import aliases do not change the dependency represented by a type selector.
// Only packages referenced by a declaration contribute to its fingerprint;
// dot imports and unresolved selectors keep the conservative fallback.
func parseShapeImports(file *ast.File) shapeImportContext {
	ctx := shapeImportContext{byName: map[string]string{}}
	counts := map[string]int{}
	type importEntry struct {
		name, source string
	}
	var entries []importEntry
	for _, spec := range file.Imports {
		source, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		if spec.Name != nil {
			name := spec.Name.Name
			if name == "_" {
				continue
			}
			if name == "." {
				ctx.dot = append(ctx.dot, source)
				continue
			}
			entries = append(entries, importEntry{name: name, source: source})
			counts[name]++
			continue
		}
		name := path.Base(source)
		ctx.unaliased = append(ctx.unaliased, source)
		entries = append(entries, importEntry{name: name, source: source})
		counts[name]++
	}
	for _, entry := range entries {
		if counts[entry.name] == 1 {
			ctx.byName[entry.name] = fmt.Sprintf("import_%x", sha256.Sum256([]byte(entry.source)))
		}
	}
	slices.Sort(ctx.unaliased)
	slices.Sort(ctx.dot)
	return ctx
}

func (ctx shapeImportContext) rewriteAndContext(nodes ...ast.Node) string {
	uncertain := false
	for _, root := range nodes {
		ast.Inspect(root, func(node ast.Node) bool {
			selector, ok := node.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			qualifier, ok := selector.X.(*ast.Ident)
			if !ok {
				return true
			}
			if canonical := ctx.byName[qualifier.Name]; canonical != "" {
				qualifier.Name = canonical
			} else if !strings.HasPrefix(qualifier.Name, "import_") {
				uncertain = true
			}
			return true
		})
	}
	var extra []string
	extra = append(extra, ctx.dot...)
	if uncertain {
		extra = append(extra, ctx.unaliased...)
	}
	if len(extra) == 0 {
		return ""
	}
	slices.Sort(extra)
	return strings.Join(slices.Compact(extra), "\n")
}
