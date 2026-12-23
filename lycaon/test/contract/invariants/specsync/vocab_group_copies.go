package specsync

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"maps"
	"slices"
)

type goVocabGroups map[types.Type]map[string][]string

type reportGroup func(token.Pos, types.Type, []string)

func (groups goVocabGroups) checkNode(info *types.Info, n ast.Node, parents []ast.Node, report reportGroup) int {
	switch node := n.(type) {
	case *ast.BinaryExpr:
		if outerComparison(node, parents) {
			return groups.checkChain(info, node, report)
		}
	case *ast.CompositeLit:
		return groups.checkTable(info, node, report)
	}
	return 0
}

func (groups goVocabGroups) checkSet(pos token.Pos, typ types.Type, values map[string]bool, report reportGroup) {
	if len(values) < 2 {
		return
	}
	members := slices.Sorted(maps.Keys(values))
	var matches []string
	for _, group := range sortedMapKeys(groups[typ]) {
		if slices.Equal(groups[typ][group], members) {
			matches = append(matches, "Is"+group)
		}
	}
	if len(matches) != 0 {
		report(pos, typ, matches)
	}
}

// Only the complete disjunction or conjunction defines the set.
func outerComparison(expr *ast.BinaryExpr, parents []ast.Node) bool {
	if expr.Op != token.LOR && expr.Op != token.LAND {
		return false
	}
	for i := len(parents) - 1; i >= 0; i-- {
		if _, ok := parents[i].(*ast.ParenExpr); ok {
			continue
		}
		parent, ok := parents[i].(*ast.BinaryExpr)
		return !ok || parent.Op != expr.Op
	}
	return true
}

func subjectPath(info *types.Info, expr ast.Expr) []types.Object {
	var path []types.Object
	for {
		switch node := ast.Unparen(expr).(type) {
		case *ast.CallExpr:
			if len(node.Args) != 1 || !info.Types[node.Fun].IsType() {
				return nil
			}
			expr = node.Args[0]
		case *ast.StarExpr:
			expr = node.X
		case *ast.SelectorExpr:
			path = append(path, info.ObjectOf(node.Sel))
			expr = node.X
		case *ast.Ident:
			return append(path, info.ObjectOf(node))
		default:
			return nil
		}
	}
}

type comparedGroup struct {
	typ    types.Type
	path   []types.Object
	values map[string]bool
}

func (groups goVocabGroups) checkChain(info *types.Info, root *ast.BinaryExpr, report reportGroup) int {
	comparison := token.EQL
	if root.Op == token.LAND {
		comparison = token.NEQ
	}
	var sets []*comparedGroup
	var collect func(ast.Expr)
	collect = func(expr ast.Expr) {
		node, ok := ast.Unparen(expr).(*ast.BinaryExpr)
		if !ok {
			return
		}
		if node.Op == root.Op {
			collect(node.X)
			collect(node.Y)
			return
		}
		if node.Op != comparison {
			return
		}
		subject, member := node.X, node.Y
		if info.Types[subject].Value != nil {
			subject, member = member, subject
		}
		val := info.Types[member].Value
		if val == nil || val.Kind() != constant.String || info.Types[subject].Value != nil {
			return
		}
		typ := types.Unalias(info.TypeOf(subject))
		if groups[typ] == nil {
			return
		}
		path := subjectPath(info, subject)
		if path == nil {
			return
		}
		for _, set := range sets {
			if set.typ == typ && slices.Equal(set.path, path) {
				set.values[constant.StringVal(val)] = true
				return
			}
		}
		sets = append(sets, &comparedGroup{typ, path, map[string]bool{constant.StringVal(val): true}})
	}
	collect(root)
	for _, set := range sets {
		groups.checkSet(root.Pos(), set.typ, set.values, report)
	}
	return len(sets)
}

func (groups goVocabGroups) checkTable(info *types.Info, lit *ast.CompositeLit, report reportGroup) int {
	m, ok := info.TypeOf(lit).Underlying().(*types.Map)
	if !ok {
		return 0
	}
	typ := types.Unalias(m.Key())
	if groups[typ] == nil {
		return 0
	}
	switch elem := m.Elem().Underlying().(type) {
	case *types.Struct:
		if elem.NumFields() != 0 {
			return 0
		}
	case *types.Basic:
		if elem.Kind() != types.Bool {
			return 0
		}
	default:
		return 0
	}
	members := map[string]bool{}
	for _, entry := range lit.Elts {
		pair, ok := entry.(*ast.KeyValueExpr)
		if !ok {
			return 0
		}
		key := info.Types[pair.Key].Value
		if key == nil || key.Kind() != constant.String {
			return 0
		}
		if _, ok := m.Elem().Underlying().(*types.Basic); ok {
			value := info.Types[pair.Value].Value
			if value == nil || value.Kind() != constant.Bool {
				return 0
			}
			if !constant.BoolVal(value) {
				continue
			}
		}
		members[constant.StringVal(key)] = true
	}
	groups.checkSet(lit.Pos(), typ, members, report)
	return 1
}
