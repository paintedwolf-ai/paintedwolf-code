package vocabtype

import (
	"go/ast"
	"go/token"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// checkVocabLiterals reports non-empty string literals compared with, switched
// on, used as map keys for, converted to, or listed beside a vocab-typed value.
// Only the value specs that declare a vocabulary's member constants are exempt.
func checkVocabLiterals(r *invariants.Run) {
	reg := Discover(r)
	prog := r.Types()
	scanned := 0
	for _, pkgPath := range prog.Order {
		pkg := prog.Packages[pkgPath]
		if pkg == nil || pkg.Info == nil {
			continue
		}
		for i, f := range pkg.Files {
			if isGeneratedGoFile(f.Rel) {
				continue
			}
			scanned++
			scanFileLiterals(r, reg, pkg, f, pkg.Syntax()[i])
		}
	}
	r.Expect(scanned, "non-generated Go files scanned for vocab literals")
}

func scanFileLiterals(r *invariants.Run, reg *Registry, pkg *invariants.TypedPackage, f *invariants.GoFile, file *ast.File) {
	reported := map[token.Pos]bool{}
	memberSpecs := memberDeclSites(pkg, reg, file)
	report := func(pos token.Pos, vt *VocabType, lit, context string) {
		if reported[pos] || memberSpecs.contains(vt, pos) {
			return
		}
		reported[pos] = true
		if constName, ok := vt.Members[lit]; ok {
			r.ReportAt(pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(pos)}, "string literal %q %s %s; use %s", lit, context, vt.Name, constName)
			return
		}
		r.ReportAt(pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(pos)}, "string literal %q %s %s; use a declared constant", lit, context, vt.Name)
	}

	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.BinaryExpr:
			checkBinaryLiteral(pkg, reg, node, report)
		case *ast.SwitchStmt:
			checkSwitchLiteral(pkg, reg, node, report)
		case *ast.CompositeLit:
			checkCompositeLiteral(pkg, reg, node, report)
		case *ast.IndexExpr:
			checkIndexLiteral(pkg, reg, node, report)
		case *ast.CallExpr:
			checkConversionLiteral(pkg, reg, node, report)
		case *ast.BasicLit:
			checkContextualLiteral(pkg, reg, node, report)
		}
		return true
	})
}

// declSites maps each vocabulary to the value specs in one file that declare
// its member constants.
type declSites map[*VocabType][]*ast.ValueSpec

func (d declSites) contains(vt *VocabType, pos token.Pos) bool {
	for _, spec := range d[vt] {
		if spec.Pos() <= pos && pos < spec.End() {
			return true
		}
	}
	return false
}

func memberDeclSites(pkg *invariants.TypedPackage, reg *Registry, file *ast.File) declSites {
	sites := declSites{}
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, raw := range gen.Specs {
			spec, ok := raw.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for _, name := range spec.Names {
				c, ok := pkg.Info.Defs[name].(*types.Const)
				if !ok {
					continue
				}
				if vt, ok := reg.Lookup(c.Type()); ok && vt.PkgPath == pkg.Path && vt.ConstIDs[c.Name()] {
					sites[vt] = append(sites[vt], spec)
					break
				}
			}
		}
	}
	return sites
}

type literalReporter func(pos token.Pos, vt *VocabType, lit, context string)

func checkBinaryLiteral(pkg *invariants.TypedPackage, reg *Registry, expr *ast.BinaryExpr, report literalReporter) {
	if expr.Op != token.EQL && expr.Op != token.NEQ {
		return
	}
	if vt, ok := unwrappedVocabExpr(pkg, reg, expr.X); ok {
		if lit, pos, ok := nonEmptyStringLit(pkg, expr.Y); ok {
			report(pos, vt, lit, "compared with")
		}
	}
	if vt, ok := unwrappedVocabExpr(pkg, reg, expr.Y); ok {
		if lit, pos, ok := nonEmptyStringLit(pkg, expr.X); ok {
			report(pos, vt, lit, "compared with")
		}
	}
}

func checkSwitchLiteral(pkg *invariants.TypedPackage, reg *Registry, stmt *ast.SwitchStmt, report literalReporter) {
	if stmt.Tag == nil || stmt.Body == nil {
		return
	}
	vt, ok := unwrappedVocabExpr(pkg, reg, stmt.Tag)
	if !ok {
		return
	}
	for _, raw := range stmt.Body.List {
		clause, ok := raw.(*ast.CaseClause)
		if !ok {
			continue
		}
		for _, caseExpr := range clause.List {
			if lit, pos, ok := nonEmptyStringLit(pkg, caseExpr); ok {
				report(pos, vt, lit, "switched on for")
			}
		}
	}
}

func checkCompositeLiteral(pkg *invariants.TypedPackage, reg *Registry, comp *ast.CompositeLit, report literalReporter) {
	tv, ok := pkg.Info.Types[comp]
	if !ok || tv.Type == nil {
		return
	}
	switch t := tv.Type.Underlying().(type) {
	case *types.Map:
		vt, ok := reg.Lookup(t.Key())
		if !ok {
			return
		}
		for _, elt := range comp.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			if lit, pos, ok := nonEmptyStringLit(pkg, kv.Key); ok {
				report(pos, vt, lit, "used as map key for")
			}
		}
	case *types.Slice:
		checkElemLiterals(pkg, reg, t.Elem(), comp.Elts, report)
	case *types.Array:
		checkElemLiterals(pkg, reg, t.Elem(), comp.Elts, report)
	}
}

func checkElemLiterals(pkg *invariants.TypedPackage, reg *Registry, elemType types.Type, elts []ast.Expr, report literalReporter) {
	vt, ok := reg.Lookup(elemType)
	if !ok {
		return
	}
	for _, elt := range elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			elt = kv.Value
		}
		if lit, pos, ok := nonEmptyStringLit(pkg, elt); ok {
			report(pos, vt, lit, "listed beside")
		}
	}
}

func checkIndexLiteral(pkg *invariants.TypedPackage, reg *Registry, idx *ast.IndexExpr, report literalReporter) {
	tv, ok := pkg.Info.Types[idx.X]
	if !ok || tv.Type == nil {
		return
	}
	m, ok := tv.Type.Underlying().(*types.Map)
	if !ok {
		return
	}
	vt, ok := reg.Lookup(m.Key())
	if !ok {
		return
	}
	if lit, pos, ok := nonEmptyStringLit(pkg, idx.Index); ok {
		report(pos, vt, lit, "used as map key for")
	}
}

func checkConversionLiteral(pkg *invariants.TypedPackage, reg *Registry, call *ast.CallExpr, report literalReporter) {
	if len(call.Args) != 1 {
		return
	}
	funTV, ok := pkg.Info.Types[call.Fun]
	if !ok || !funTV.IsType() {
		return
	}
	vt, ok := reg.Lookup(funTV.Type)
	if !ok {
		return
	}
	if lit, pos, ok := nonEmptyStringLit(pkg, call.Args[0]); ok {
		report(pos, vt, lit, "converted to")
	}
}

func checkContextualLiteral(pkg *invariants.TypedPackage, reg *Registry, lit *ast.BasicLit, report literalReporter) {
	if lit.Kind != token.STRING {
		return
	}
	s, ok := invariants.LiteralString(lit)
	if !ok || s == "" {
		return
	}
	tv, ok := pkg.Info.Types[lit]
	if !ok {
		return
	}
	if vt, ok := reg.Lookup(tv.Type); ok {
		report(lit.Pos(), vt, s, "used as")
	}
}
