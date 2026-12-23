package hintsites

import (
	"go/ast"
	"go/token"
	"maps"
	"slices"
	"strings"
)

type binding struct {
	typ    string
	values []string
}
type source struct {
	returnsCode bool
	inventory   *Inventory
	pkg         string
	imports     map[string]string
	locals      map[string]binding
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
	case *ast.IndexExpr:
		if s.inventory.rejections != nil {
			return []string{"#" + s.qualified(n.X)}
		}
	case *ast.BasicLit:
		if n.Kind == token.STRING {
			// Keep the quotes to distinguish literal text from symbolic references.
			return []string{n.Value}
		}
	case *ast.Ident:
		if local, ok := s.locals[n.Name]; ok {
			return local.values
		}
		return []string{"@" + s.pkg + "." + n.Name}
	case *ast.CallExpr:
		if len(n.Args) == 0 {
			if sel, ok := ast.Unparen(n.Fun).(*ast.SelectorExpr); ok && sel.Sel.Name == "String" {
				return s.value(sel.X)
			}
		}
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

// Package functions and methods occupy different namespaces. In particular,
// an unrelated method must not inherit the identity of a package function.
func (s *source) callOwner(c *ast.CallExpr, producer sink) string {
	method := strings.Contains(producer.owner, ".")
	switch fun := ast.Unparen(c.Fun).(type) {
	case *ast.Ident:
		if _, shadow := s.locals[fun.Name]; !shadow && !method {
			return s.pkg
		}
	case *ast.SelectorExpr:
		if base, ok := ast.Unparen(fun.X).(*ast.Ident); ok {
			if _, local := s.locals[base.Name]; !local {
				if !method {
					return s.imports[base.Name]
				}
				return ""
			}
		}
		if method {
			return s.qualified(fun.X)
		}
	}
	return ""
}

func (s *source) calls(expr ast.Node) {
	if expr == nil {
		return
	}
	ast.Inspect(expr, func(node ast.Node) bool {
		if s.inventory.rejections != nil {
			s.refusal(node)
		}
		switch n := node.(type) {
		case *ast.FuncLit:
			outer := s.returnsCode
			s.returnsCode = false
			s.function(nil, n.Type, n.Body)
			s.returnsCode = outer
			return false
		case *ast.CallExpr:
			producer, ok := producers[callName(n)]
			if !ok || len(n.Args) <= producer.arg {
				return true
			}
			owner := s.callOwner(n, producer)
			if owner == "" {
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
					if k == 0 && len(n.Rhs) == 1 && len(n.Lhs) == 2 {
						if x, ok := n.Rhs[0].(*ast.IndexExpr); ok {
							b.values = s.value(x)
						}
					}
					pending[id.Name] = b
				}
			}
			maps.Copy(s.locals, pending)
		case *ast.IfStmt:
			if n.Init != nil {
				body := *n
				body.Init = nil
				s.block(&ast.BlockStmt{List: []ast.Stmt{n.Init, &body}})
				continue
			}
			s.calls(n.Cond)
			other := &ast.BlockStmt{}
			if n.Else != nil {
				other.List = []ast.Stmt{n.Else}
			}
			s.alternatives(n.Body, other)
		case *ast.SwitchStmt:
			if n.Init != nil {
				body := *n
				body.Init = nil
				s.block(&ast.BlockStmt{List: []ast.Stmt{n.Init, &body}})
				continue
			}
			s.calls(n.Tag)
			s.cases(n.Body)
		case *ast.RangeStmt:
			s.calls(n.X)
			names := []ast.Expr{}
			for _, name := range []ast.Expr{n.Key, n.Value} {
				if name != nil {
					names = append(names, name)
				}
			}
			assignment := &ast.AssignStmt{Lhs: names, Tok: n.Tok}
			s.alternatives(&ast.BlockStmt{List: []ast.Stmt{assignment, n.Body}}, &ast.BlockStmt{})
		case *ast.ForStmt:
			if n.Init != nil {
				body := *n
				body.Init = nil
				s.block(&ast.BlockStmt{List: []ast.Stmt{n.Init, &body}})
				continue
			}
			s.calls(n.Cond)
			s.alternatives(n.Body, &ast.BlockStmt{})
			s.calls(n.Post)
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

func (s *source) cases(body *ast.BlockStmt) {
	var branches []*ast.BlockStmt
	hasDefault := false
	for _, stmt := range body.List {
		clause := stmt.(*ast.CaseClause)
		hasDefault = hasDefault || clause.List == nil
		for _, cond := range clause.List {
			s.calls(cond)
		}
		branches = append(branches, &ast.BlockStmt{List: clause.Body})
	}
	if !hasDefault {
		branches = append(branches, &ast.BlockStmt{})
	}
	s.alternatives(branches...)
}

// A value survives a conditional only when at least one arm retains it.
func (s *source) alternatives(branches ...*ast.BlockStmt) {
	base := s.locals
	var joined map[string]binding
	for _, branch := range branches {
		s.locals = maps.Clone(base)
		s.block(branch)
		if joined == nil {
			joined = s.locals
			continue
		}
		for name, left := range joined {
			right := s.locals[name]
			if left.typ != right.typ {
				left.typ = ""
			}
			for _, v := range right.values {
				if !slices.Contains(left.values, v) {
					left.values = append(slices.Clone(left.values), v)
				}
			}
			joined[name] = left
		}
	}
	maps.Copy(base, joined)
	s.locals = base
}
