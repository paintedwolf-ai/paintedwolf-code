package vocabtype

import (
	"go/ast"
	"go/token"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// fieldConsumer reads a vocab-typed struct field and refuses, with an error,
// every member outside accepted.
type fieldConsumer struct {
	pos      token.Pos
	what     string
	accepted map[string]bool
}

// fieldProduction is one constant member written into a vocab-typed field.
type fieldProduction struct {
	pos    token.Pos
	member string
}

type fieldFlow struct {
	vt        *VocabType
	produced  []fieldProduction
	consumers []fieldConsumer
}

type fieldFlows map[*types.Var]*fieldFlow

func (flows fieldFlows) of(field *types.Var, vt *VocabType) *fieldFlow {
	field = field.Origin()
	flow := flows[field]
	if flow == nil {
		flow = &fieldFlow{vt: vt}
		flows[field] = flow
	}
	return flow
}

// checkFieldProducersMeetConsumers reports a constant vocab member written into
// a struct field when a fail-closed consumer of that field refuses it. A
// fail-closed consumer is a switch on the field whose cases each return a
// mapped result and whose default returns an error, or a call on the field to
// a generated lookup method whose miss returns an error. The analysis is per
// field, not per value flow: every constant written anywhere must be accepted
// by every such consumer.
func checkFieldProducersMeetConsumers(r *invariants.Run) {
	reg := Discover(r)
	prog := r.Types()
	flows := fieldFlows{}
	for _, pkgPath := range prog.Order {
		pkg := prog.Packages[pkgPath]
		if pkg == nil || pkg.Info == nil {
			continue
		}
		for _, file := range pkg.Syntax() {
			scanFieldFlows(prog, reg, pkg, file, flows)
		}
	}
	owners := map[*types.Var]string{}
	produced, consumers := 0, 0
	for field, flow := range flows {
		produced += len(flow.produced)
		consumers += len(flow.consumers)
		for _, consumer := range flow.consumers {
			for _, production := range flow.produced {
				if consumer.accepted[production.member] {
					continue
				}
				key := fieldKey(field, owners) + "=" + production.member
				r.ReportAt(production.pos, invariants.ID{Call: "check", Finding: "violation", Key: key}, "%s receives %s %q, which the fail-closed %s at %s refuses",
					fieldKey(field, owners), flow.vt.Name, production.member, consumer.what, r.Go().Position(consumer.pos))
			}
		}
	}
	r.Expect(produced, "constant vocab members written into struct fields")
	r.Expect(consumers, "fail-closed consumers of vocab-typed struct fields")
}

func scanFieldFlows(prog *invariants.Program, reg *Registry, pkg *invariants.TypedPackage, file *ast.File, flows fieldFlows) {
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CompositeLit:
			var structType *types.Struct
			if tv, ok := pkg.Info.Types[node]; ok && tv.Type != nil {
				structType, _ = types.Unalias(tv.Type).Underlying().(*types.Struct)
			}
			for i, elt := range node.Elts {
				if kv, ok := elt.(*ast.KeyValueExpr); ok {
					key, ok := kv.Key.(*ast.Ident)
					if !ok {
						continue
					}
					if field, ok := pkg.Info.Uses[key].(*types.Var); ok && field.IsField() {
						recordProduction(pkg, reg, flows, field, kv.Value)
					}
					continue
				}
				if structType != nil && i < structType.NumFields() {
					recordProduction(pkg, reg, flows, structType.Field(i), elt)
				}
			}
		case *ast.AssignStmt:
			if node.Tok != token.ASSIGN || len(node.Lhs) != len(node.Rhs) {
				return true
			}
			for i, lhs := range node.Lhs {
				if field, _, ok := vocabField(pkg, reg, lhs); ok {
					recordProduction(pkg, reg, flows, field, node.Rhs[i])
				}
			}
		case *ast.SwitchStmt:
			recordSwitchConsumer(prog, reg, pkg, node, flows)
		case *ast.BlockStmt:
			recordLookupConsumers(prog, reg, pkg, node.List, flows)
		case *ast.CaseClause:
			recordLookupConsumers(prog, reg, pkg, node.Body, flows)
		case *ast.CommClause:
			recordLookupConsumers(prog, reg, pkg, node.Body, flows)
		}
		return true
	})
}

func recordProduction(pkg *invariants.TypedPackage, reg *Registry, flows fieldFlows, field *types.Var, value ast.Expr) {
	vt, ok := fieldVocab(reg, field)
	if !ok {
		return
	}
	if member, ok := vocabMemberValue(pkg, value, vt); ok {
		flow := flows.of(field, vt)
		flow.produced = append(flow.produced, fieldProduction{pos: value.Pos(), member: member})
	}
}

// recordSwitchConsumer records a switch on a vocab-typed field that maps each
// listed member to a result and refuses the rest. Switches whose cases do work
// or refuse are gates over values a caller already narrowed, not mappings.
func recordSwitchConsumer(prog *invariants.Program, reg *Registry, pkg *invariants.TypedPackage, stmt *ast.SwitchStmt, flows fieldFlows) {
	if stmt.Tag == nil || stmt.Body == nil {
		return
	}
	field, vt, ok := vocabField(pkg, reg, unwrapStringConversion(pkg, stmt.Tag))
	if !ok {
		return
	}
	accepted := map[string]bool{}
	failClosed := false
	for _, raw := range stmt.Body.List {
		clause, ok := raw.(*ast.CaseClause)
		if !ok {
			return
		}
		if clause.List == nil {
			failClosed = stmtsAlwaysReturnError(prog, pkg, clause.Body)
			continue
		}
		if !returnsMappedResult(pkg, clause.Body) {
			return
		}
		for _, expr := range clause.List {
			if member, ok := vocabMemberValue(pkg, expr, vt); ok {
				accepted[member] = true
			}
		}
	}
	if failClosed {
		flow := flows.of(field, vt)
		flow.consumers = append(flow.consumers, fieldConsumer{pos: stmt.Pos(), what: "switch on " + vt.Name, accepted: accepted})
	}
}

// returnsMappedResult reports whether body is one return whose error results
// are all nil.
func returnsMappedResult(pkg *invariants.TypedPackage, body []ast.Stmt) bool {
	if len(body) != 1 {
		return false
	}
	ret, ok := body[0].(*ast.ReturnStmt)
	if !ok || len(ret.Results) == 0 {
		return false
	}
	for _, res := range ret.Results {
		if id, ok := ast.Unparen(res).(*ast.Ident); ok && pkg.Info.Uses[id] == types.Universe.Lookup("nil") {
			continue
		}
		tv, ok := pkg.Info.Types[ast.Unparen(res)]
		if !ok || tv.Type == nil || types.Implements(tv.Type, errorInterface) {
			return false
		}
	}
	return true
}

// vocabField resolves expr, a selector of a struct field whose type is a
// vocabulary type, to the field.
func vocabField(pkg *invariants.TypedPackage, reg *Registry, expr ast.Expr) (*types.Var, *VocabType, bool) {
	sel, ok := ast.Unparen(expr).(*ast.SelectorExpr)
	if !ok {
		return nil, nil, false
	}
	selection, ok := pkg.Info.Selections[sel]
	if !ok || selection.Kind() != types.FieldVal {
		return nil, nil, false
	}
	field, ok := selection.Obj().(*types.Var)
	if !ok {
		return nil, nil, false
	}
	vt, ok := fieldVocab(reg, field)
	return field, vt, ok
}

func fieldVocab(reg *Registry, field *types.Var) (*VocabType, bool) {
	named, ok := types.Unalias(field.Type()).(*types.Named)
	if !ok {
		return nil, false
	}
	vt, ok := reg.ByType[named]
	return vt, ok
}

// unwrapStringConversion returns v for string(v), and expr otherwise.
func unwrapStringConversion(pkg *invariants.TypedPackage, expr ast.Expr) ast.Expr {
	expr = ast.Unparen(expr)
	call, ok := expr.(*ast.CallExpr)
	if !ok || len(call.Args) != 1 {
		return expr
	}
	if tv, ok := pkg.Info.Types[call.Fun]; ok && tv.IsType() {
		if basic, ok := tv.Type.(*types.Basic); ok && basic.Kind() == types.String {
			return ast.Unparen(call.Args[0])
		}
	}
	return expr
}

// fieldKey names a field by its package and declaring struct, for reports and
// exemptions.
func fieldKey(field *types.Var, owners map[*types.Var]string) string {
	if key, ok := owners[field]; ok {
		return key
	}
	key := field.Pkg().Name() + "." + field.Name()
	scope := field.Pkg().Scope()
	for _, name := range scope.Names() {
		obj, ok := scope.Lookup(name).(*types.TypeName)
		if !ok {
			continue
		}
		st, ok := obj.Type().Underlying().(*types.Struct)
		if !ok {
			continue
		}
		for i := range st.NumFields() {
			if st.Field(i) == field {
				key = field.Pkg().Name() + "." + name + "." + field.Name()
			}
		}
	}
	owners[field] = key
	return key
}
