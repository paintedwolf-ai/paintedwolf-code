package commandsurface

import "strings"

// WalkSimpleCommands visits every SimpleCommand anywhere in stmts — including
// pipelines, boolean lists, groups, conditionals, loops, case arms, functions,
// traps, timed pipelines, and nested command/parameter/arithmetic/redirection
// substitutions.
func WalkSimpleCommands(stmts []Statement, visit func(SimpleCommand)) {
	if visit == nil {
		return
	}
	w := simpleCommandWalker{visitSimple: visit}
	w.walkStmts(stmts)
}

// WalkStatements visits every Statement anywhere in stmts, including nested
// compound commands and substitutions.
func WalkStatements(stmts []Statement, visit func(Statement)) {
	if visit == nil {
		return
	}
	w := simpleCommandWalker{visitStmt: visit}
	w.walkStmts(stmts)
}

// WalkWordNodes visits every WordNode anywhere in stmts, including redirects,
// here-documents, assignments, tests, arithmetic, and nested substitutions.
func WalkWordNodes(stmts []Statement, visit func(WordNode)) {
	if visit == nil {
		return
	}
	w := simpleCommandWalker{visitWord: visit}
	w.walkStmts(stmts)
}

// StaticWordText returns the literal text of word when it contains only
// statically known literal/quoted parts (no expansions or substitutions).
func StaticWordText(word DeferredWord) (string, bool) {
	if len(word.Parts) == 0 {
		return "", false
	}
	var b strings.Builder
	for _, part := range word.Parts {
		if !appendStaticWordPart(&b, part) {
			return "", false
		}
	}
	return b.String(), true
}

func appendStaticWordPart(b *strings.Builder, node WordNode) bool {
	switch n := node.(type) {
	case LiteralPart:
		b.WriteString(n.Value)
		return true
	case SingleQuotedPart:
		b.WriteString(n.Value)
		return true
	case DoubleQuotedPart:
		for _, inner := range n.Parts {
			if !appendStaticWordPart(b, inner) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

type simpleCommandWalker struct {
	visitSimple func(SimpleCommand)
	visitStmt   func(Statement)
	visitWord   func(WordNode)
}

func (w simpleCommandWalker) walkStmts(list []Statement) {
	for _, s := range list {
		w.walkStmt(s)
	}
}

func (w simpleCommandWalker) walkStmt(stmt Statement) {
	if w.visitStmt != nil {
		w.visitStmt(stmt)
	}
	for _, redir := range stmt.Redirects {
		w.walkWord(redir.Target)
		if redir.HereDocument != nil {
			w.walkWord(*redir.HereDocument)
		}
	}
	switch cmd := stmt.Command.(type) {
	case SimpleCommand:
		for _, a := range cmd.Assignments {
			if a.Index != nil {
				w.walkArith(a.Index)
			}
			w.walkWord(a.Value)
			for _, elem := range a.Array {
				w.walkWord(elem)
			}
		}
		for _, word := range cmd.Words {
			w.walkWord(word)
		}
		if w.visitSimple != nil {
			w.visitSimple(cmd)
		}
	case EnvironmentDeclaration:
		for _, a := range cmd.Assignments {
			w.walkWord(a.Value)
		}
		for _, word := range cmd.Words {
			w.walkWord(word)
		}
	case StatementGroup:
		w.walkStmts(cmd.Statements)
	case BinaryCommand:
		w.walkStmt(cmd.Left)
		w.walkStmt(cmd.Right)
	case Conditional:
		w.walkStmts(cmd.Condition)
		w.walkStmts(cmd.Then)
		if cmd.Else != nil {
			w.walkStmt(Statement{Command: *cmd.Else})
		}
	case WhileLoop:
		w.walkStmts(cmd.Condition)
		w.walkStmts(cmd.Body)
	case CaseStatement:
		w.walkWord(cmd.Word)
		for _, item := range cmd.Items {
			for _, pat := range item.Patterns {
				w.walkWord(pat)
			}
			w.walkStmts(item.Body)
		}
	case ForLoop:
		for _, item := range cmd.Items {
			w.walkWord(item)
		}
		w.walkStmts(cmd.Body)
	case FunctionDeclaration:
		w.walkStmt(cmd.Body)
	case TestExpression:
		w.walkTest(cmd.Expression)
	case ArithmeticCommand:
		w.walkArith(cmd.Expression)
	case TrapCommand:
		w.walkStmts(cmd.Statements)
	case TimedCommand:
		w.walkStmts(cmd.Pipeline)
	}
}

func (w simpleCommandWalker) walkWord(word DeferredWord) {
	w.walkNodes(word.Parts)
}

func (w simpleCommandWalker) walkNodes(nodes []WordNode) {
	for _, node := range nodes {
		if w.visitWord != nil {
			w.visitWord(node)
		}
		switch v := node.(type) {
		case DoubleQuotedPart:
			w.walkNodes(v.Parts)
		case BracePart:
			for _, alt := range v.Alternatives {
				w.walkWord(alt)
			}
		case ParameterPart:
			for _, pw := range v.Words() {
				w.walkWord(pw)
			}
		case SubstitutionPart:
			w.walkStmts(v.Statements)
		case ArithmeticPart:
			w.walkArith(v.Expression)
		}
	}
}

func (w simpleCommandWalker) walkTest(n TestNode) {
	switch v := n.(type) {
	case TestWord:
		w.walkWord(v.Word)
	case UnaryPredicate:
		w.walkTest(v.Operand)
	case BinaryPredicate:
		w.walkTest(v.Left)
		w.walkTest(v.Right)
	case GroupedPredicate:
		w.walkTest(v.Expression)
	}
}

func (w simpleCommandWalker) walkArith(n ArithmeticNode) {
	switch v := n.(type) {
	case ArithmeticOperand:
		w.walkWord(v.Word)
	case ArithmeticUnary:
		w.walkArith(v.Operand)
	case ArithmeticBinary:
		w.walkArith(v.Left)
		w.walkArith(v.Right)
	}
}
