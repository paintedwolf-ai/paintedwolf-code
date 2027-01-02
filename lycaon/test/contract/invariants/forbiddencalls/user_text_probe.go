package forbiddencalls

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var userTextProbes = []string{"Contains", "HasPrefix", "HasSuffix", "EqualFold", "MatchString"}

var userTextParams = []string{"userPrompt", "userMessage", "message", "text"}

// userTextScan follows the user's text and the outcomes of probing it through one function.
type userTextScan struct {
	run    *invariants.Run
	info   *types.Info
	file   *invariants.GoFile
	fn     *ast.FuncDecl
	text   map[types.Object]bool
	probed map[types.Object]bool
}

func newUserTextScan(r *invariants.Run, info *types.Info, f *invariants.GoFile, fn *ast.FuncDecl) *userTextScan {
	s := &userTextScan{run: r, info: info, file: f, fn: fn, text: map[types.Object]bool{}, probed: map[types.Object]bool{}}
	for _, field := range fn.Type.Params.List {
		for _, name := range field.Names {
			if slices.Contains(userTextParams, name.Name) {
				s.text[info.ObjectOf(name)] = true
			}
		}
	}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			for i, value := range n.Rhs {
				if id, ok := n.Lhs[i].(*ast.Ident); ok {
					s.follow(id, value)
				}
			}
		case *ast.ValueSpec:
			for i, value := range n.Values {
				s.follow(n.Names[i], value)
			}
		}
		return true
	})
	return s
}

func (s *userTextScan) follow(name *ast.Ident, value ast.Expr) {
	obj := s.info.ObjectOf(name)
	if obj == nil {
		return
	}
	if s.isUserText(value) {
		s.text[obj] = true
	}
	if s.probes(value) {
		s.probed[obj] = true
	}
}

func (s *userTextScan) probes(expr ast.Expr) bool {
	if expr == nil {
		return false
	}
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			name := invariants.CalleeName(n)
			found = found || slices.Contains(userTextProbes, name) && len(n.Args) > 0 && s.isUserText(n.Args[0]) && !probesNewline(name, n)
		case *ast.Ident:
			found = found || s.probed[s.info.ObjectOf(n)]
		}
		return !found
	})
	return found
}

func (s *userTextScan) delivers(node ast.Node) bool {
	return s.deliversBetween(node, node.Pos(), node.End())
}

func (s *userTextScan) deliversBetween(node ast.Node, from, to token.Pos) bool {
	found := false
	invariants.CallExprs(node, func(call *ast.CallExpr) {
		found = found || call.Pos() >= from && call.Pos() < to && deliversGuidance(s.run, s.file, call)
	})
	return found
}

// probeControlsGuidance reports a probe that decides whether guidance is delivered: from a branch
// it selects, or by leaving before the delivery that follows.
func (s *userTextScan) probeControlsGuidance() bool {
	found := false
	var enclosing []ast.Node
	ast.Inspect(s.fn, func(n ast.Node) bool {
		if n == nil {
			enclosing = enclosing[:len(enclosing)-1]
			return false
		}
		if found {
			return false
		}
		switch n := n.(type) {
		case *ast.IfStmt:
			found = s.probes(n.Cond) && s.branchesControlGuidance(enclosing, n, n.Body, n.Else)
		case *ast.SwitchStmt:
			for i, clause := range n.Body.List {
				if s.probes(n.Tag) || slices.ContainsFunc(clause.(*ast.CaseClause).List, s.probes) {
					found = s.branchesControlGuidance(enclosing, n, n.Body.List[i:]...)
					break
				}
			}
		}
		if found {
			return false
		}
		enclosing = append(enclosing, n)
		return true
	})
	return found
}

func (s *userTextScan) branchesControlGuidance(enclosing []ast.Node, statement ast.Stmt, branches ...ast.Stmt) bool {
	for _, branch := range branches {
		if branch == nil {
			continue
		}
		if s.delivers(branch) {
			return true
		}
		returns, leavesRound := exits(statement, branch)
		for i := len(enclosing) - 1; i >= 0 && (returns || leavesRound); i-- {
			switch outer := enclosing[i].(type) {
			case *ast.ForStmt, *ast.RangeStmt:
				if leavesRound && s.deliversBetween(outer, statement.End(), outer.End()) {
					return true
				}
				leavesRound = false
			case *ast.FuncLit, *ast.FuncDecl:
				if returns && s.deliversBetween(outer, statement.End(), outer.End()) {
					return true
				}
				returns, leavesRound = false, false
			}
		}
	}
	return false
}

// exits reports whether branch can leave the function, or the current round of the loop around
// statement.
func exits(statement, branch ast.Stmt) (returns, leavesRound bool) {
	_, inSwitch := statement.(*ast.SwitchStmt)
	var walk func(node ast.Node, ownBreak, ownContinue bool)
	walk = func(node ast.Node, ownBreak, ownContinue bool) {
		ast.Inspect(node, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.FuncLit:
				return false
			case *ast.ReturnStmt:
				returns = true
			case *ast.BranchStmt:
				leavesRound = leavesRound || n.Label != nil || n.Tok == token.BREAK && !ownBreak || n.Tok == token.CONTINUE && !ownContinue
			case *ast.ForStmt, *ast.RangeStmt:
				if n != node {
					walk(n, true, true)
					return false
				}
			case *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
				if n != node {
					walk(n, true, ownContinue)
					return false
				}
			}
			return true
		})
	}
	walk(branch, inSwitch, false)
	return returns, leavesRound
}

func probesNewline(name string, call *ast.CallExpr) bool {
	if name != "Contains" || len(call.Args) < 2 {
		return false
	}
	value, _ := invariants.LiteralString(call.Args[1])
	return value == "\n"
}

func (s *userTextScan) isUserText(expr ast.Expr) bool {
	switch e := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return s.text[s.info.ObjectOf(e)] || slices.Contains(userTextParams, e.Name)
	case *ast.CallExpr:
		if res := s.run.ResolveCall(s.file, e); res.IsResolved() && res.Object.Recv == "" && res.Object.Pkg == "strings" {
			switch res.Object.Name {
			case "TrimSpace", "ToLower", "ToUpper":
				return len(e.Args) > 0 && s.isUserText(e.Args[0])
			}
		}
	case *ast.SelectorExpr:
		if sel := s.info.Selections[e]; sel != nil && sel.Kind() == types.FieldVal && sel.Obj().Name() == "Content" {
			if named, ok := pointee(sel.Recv()).(*types.Named); ok && named.Obj().Pkg() != nil &&
				named.Obj().Pkg().Path() == "github.com/lycaon/lycaon/pkg/api" && named.Obj().Name() == "Message" {
				return true
			}
		}
		if id, ok := e.X.(*ast.Ident); ok {
			return s.text[s.info.ObjectOf(id)] || slices.Contains(userTextParams, id.Name)
		}
	}
	return false
}
