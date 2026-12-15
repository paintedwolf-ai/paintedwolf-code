package hintsites

import (
	"go/ast"
	"go/token"
	"maps"
	"slices"
	"strconv"
	"strings"
)

type binding struct {
	typ    string
	values []string
}
type source struct {
	inventory *Inventory
	pkg       string
	imports   map[string]string
	locals    map[string]binding
}

func callName(c *ast.CallExpr) string {
	switch f := ast.Unparen(c.Fun).(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		return f.Sel.Name
	}
	return ""
}

// qualified follows a declared receiver, a struct field chain or an
// explicitly imported package. Unresolved expressions cannot prove emission.
func (s *source) qualified(expr ast.Expr) string {
	switch n := ast.Unparen(expr).(type) {
	case *ast.StarExpr:
		return s.qualified(n.X)
	case *ast.CompositeLit:
		return s.qualified(n.Type)
	case *ast.Ident:
		if local, ok := s.locals[n.Name]; ok {
			return local.typ
		}
		if pkg, ok := s.imports[n.Name]; ok {
			return pkg
		}
		return s.pkg + "." + n.Name
	case *ast.SelectorExpr:
		if owner := s.qualified(n.X); owner != "" {
			return owner + "." + n.Sel.Name
		}
	}
	return ""
}

func (s *source) value(expr ast.Expr) []string {
	switch n := ast.Unparen(expr).(type) {
	case *ast.BasicLit:
		if n.Kind == token.STRING {
			if text, err := strconv.Unquote(n.Value); err == nil {
				return []string{text}
			}
		}
	case *ast.Ident:
		if local, ok := s.locals[n.Name]; ok {
			return local.values
		}
		return []string{"@" + s.pkg + "." + n.Name}
	case *ast.SelectorExpr:
		if name := s.qualified(n); name != "" {
			return []string{"@" + name}
		}
	}
	return nil
}

func (s *source) function(recv *ast.FieldList, typ *ast.FuncType, body *ast.BlockStmt) {
	outer := s.locals
	s.locals = maps.Clone(outer)
	if s.locals == nil {
		s.locals = map[string]binding{}
	}
	for _, list := range []*ast.FieldList{recv, typ.Params, typ.Results} {
		if list == nil {
			continue
		}
		for _, p := range list.List {
			for _, id := range p.Names {
				s.locals[id.Name] = binding{typ: s.qualified(p.Type)}
			}
		}
	}
	s.block(body)
	s.locals = outer
}

func (s *source) calls(expr ast.Node) {
	if expr == nil {
		return
	}
	ast.Inspect(expr, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.FuncLit:
			s.function(nil, n.Type, n.Body)
			return false
		case *ast.CallExpr:
			producer, ok := producers[callName(n)]
			if !ok || len(n.Args) <= producer.arg {
				return true
			}
			name := s.qualified(n.Fun)
			owner, ok := strings.CutSuffix(name, "."+callName(n))
			if !ok {
				return true
			}
			if v := s.value(n.Args[producer.arg]); len(v) > 0 {
				s.inventory.sites = append(s.inventory.sites, candidate{producer, owner, v})
			}
		}
		return true
	})
}

// Track direct definitions, explicit overwrites and both alternatives of
// a conditional. Nested declarations must not update an outer binding.
func (s *source) block(block *ast.BlockStmt) {
	outer := s.locals
	s.locals = maps.Clone(outer)
	declared := map[string]bool{}
	for _, stmt := range block.List {
		switch n := stmt.(type) {
		case *ast.DeclStmt:
			for _, spec := range n.Decl.(*ast.GenDecl).Specs {
				if v, ok := spec.(*ast.ValueSpec); ok {
					s.calls(v)
					for k, id := range v.Names {
						b := binding{typ: s.qualified(v.Type)}
						if len(v.Values) == len(v.Names) {
							b.values = s.value(v.Values[k])
						}
						s.locals[id.Name] = b
						declared[id.Name] = true
					}
				}
			}
		case *ast.AssignStmt:
			s.calls(n)
			pending := map[string]binding{}
			for k, lhs := range n.Lhs {
				if id, ok := lhs.(*ast.Ident); ok {
					var b binding
					if n.Tok == token.DEFINE {
						declared[id.Name] = true
					}
					if len(n.Rhs) == len(n.Lhs) && (n.Tok == token.DEFINE || n.Tok == token.ASSIGN) {
						b = binding{typ: s.qualified(n.Rhs[k]), values: s.value(n.Rhs[k])}
					}
					pending[id.Name] = b
				}
			}
			maps.Copy(s.locals, pending)
		case *ast.IfStmt:
			s.branch(n)
		case *ast.BlockStmt:
			s.block(n)
		default:
			s.calls(n)
		}
	}
	for name := range outer {
		if !declared[name] {
			outer[name] = s.locals[name]
		}
	}
	s.locals = outer
}

func (s *source) branch(n *ast.IfStmt) {
	base := s.locals
	s.locals = maps.Clone(base)
	if n.Init != nil {
		s.calls(n.Init)
		if init, ok := n.Init.(*ast.AssignStmt); ok {
			for _, lhs := range init.Lhs {
				if id, ok := lhs.(*ast.Ident); ok {
					s.locals[id.Name] = binding{}
				}
			}
		}
	}
	s.calls(n.Cond)
	other := maps.Clone(s.locals)
	s.block(n.Body)
	then := s.locals
	s.locals = other
	switch alt := n.Else.(type) {
	case *ast.BlockStmt:
		s.block(alt)
	case *ast.IfStmt:
		s.branch(alt)
	}
	for name := range base {
		left, right := then[name], other[name]
		if left.typ != right.typ {
			left.typ = ""
		}
		for _, v := range right.values {
			if !slices.Contains(left.values, v) {
				left.values = append(slices.Clone(left.values), v)
			}
		}
		base[name] = left
	}
	s.locals = base
}
