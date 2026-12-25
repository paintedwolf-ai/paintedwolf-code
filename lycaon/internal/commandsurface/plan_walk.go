package commandsurface

import "strings"

// PlanVisitor receives what a walk over a plan comes to. A nil function skips
// its kind; what the kind holds is walked all the same.
type PlanVisitor struct {
	// Statement, Redirect, Part and Arithmetic come before what they hold.
	Statement func(Statement)
	Redirect  func(ProgramRedirect)
	// Part is told whether double quotes surround it.
	Part       func(part WordNode, quoted bool)
	Arithmetic func(ArithmeticNode)
	// Command comes after the words and statements it holds.
	Command func(CommandNode)
}

// WalkPlan visits everything in the statements in source order, at any depth:
// whatever can hold a command is entered.
func WalkPlan(statements []Statement, visitor PlanVisitor) {
	planWalker(visitor).statements(statements)
}

// WalkSimpleCommands visits every simple command of the statements, each after
// the commands its own words hold.
func WalkSimpleCommands(statements []Statement, visit func(SimpleCommand)) {
	if visit == nil {
		return
	}
	WalkPlan(statements, PlanVisitor{Command: func(command CommandNode) {
		if simple, ok := command.(SimpleCommand); ok {
			visit(simple)
		}
	}})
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

type planWalker PlanVisitor

func (w planWalker) statements(list []Statement) {
	for _, s := range list {
		w.statement(s)
	}
}

func (w planWalker) statement(s Statement) {
	if w.Statement != nil {
		w.Statement(s)
	}
	for _, redirect := range s.Redirects {
		if w.Redirect != nil {
			w.Redirect(redirect)
		}
		w.word(redirect.Target)
		if redirect.HereDocument != nil {
			w.word(*redirect.HereDocument)
		}
	}
	w.command(s.Command)
}

func (w planWalker) command(node CommandNode) {
	switch command := node.(type) {
	case SimpleCommand:
		w.assignments(command.Assignments)
		w.words(command.Words)
	case EnvironmentDeclaration:
		w.assignments(command.Assignments)
		w.words(command.Words)
	case StatementGroup:
		w.statements(command.Statements)
	case BinaryCommand:
		w.statement(command.Left)
		w.statement(command.Right)
	case Conditional:
		w.statements(command.Condition)
		w.statements(command.Then)
		if command.Else != nil {
			w.command(*command.Else)
		}
	case WhileLoop:
		w.statements(command.Condition)
		w.statements(command.Body)
	case CaseStatement:
		w.word(command.Word)
		for _, item := range command.Items {
			w.words(item.Patterns)
			w.statements(item.Body)
		}
	case ForLoop:
		w.words(command.Items)
		w.statements(command.Body)
	case FunctionDeclaration:
		w.statement(command.Body)
	case TestExpression:
		w.test(command.Expression)
	case ArithmeticCommand:
		w.arithmetic(command.Expression)
	case TrapCommand:
		w.statements(command.Statements)
	case TimedCommand:
		w.statements(command.Pipeline)
	}
	if w.Command != nil && node != nil {
		w.Command(node)
	}
}

func (w planWalker) assignments(list []Assignment) {
	for _, assignment := range list {
		w.arithmetic(assignment.Index)
		w.word(assignment.Value)
		w.words(assignment.Array)
	}
}

func (w planWalker) words(list []DeferredWord) {
	for _, word := range list {
		w.word(word)
	}
}

func (w planWalker) word(word DeferredWord) { w.parts(word.Parts, false) }

func (w planWalker) parts(nodes []WordNode, quoted bool) {
	for _, node := range nodes {
		if w.Part != nil {
			w.Part(node, quoted)
		}
		switch part := node.(type) {
		case DoubleQuotedPart:
			w.parts(part.Parts, true)
		case BracePart:
			w.words(part.Alternatives)
		case ParameterPart:
			w.arithmetic(part.Index)
			if part.Slice != nil {
				w.arithmetic(part.Slice.Offset)
				w.arithmetic(part.Slice.Length)
			}
			if part.Argument != nil {
				w.parts(part.Argument.Parts, quoted)
			}
			if part.Replacement != nil {
				w.parts(part.Replacement.Parts, quoted)
			}
		case SubstitutionPart:
			w.statements(part.Statements)
		case ArithmeticPart:
			w.arithmetic(part.Expression)
		}
	}
}

func (w planWalker) test(node TestNode) {
	switch test := node.(type) {
	case TestWord:
		w.word(test.Word)
	case UnaryPredicate:
		w.test(test.Operand)
	case BinaryPredicate:
		w.test(test.Left)
		w.test(test.Right)
	case GroupedPredicate:
		w.test(test.Expression)
	}
}

func (w planWalker) arithmetic(node ArithmeticNode) {
	if node == nil {
		return
	}
	if w.Arithmetic != nil {
		w.Arithmetic(node)
	}
	switch arithmetic := node.(type) {
	case ArithmeticOperand:
		w.word(arithmetic.Word)
	case ArithmeticUnary:
		w.arithmetic(arithmetic.Operand)
	case ArithmeticBinary:
		w.arithmetic(arithmetic.Left)
		w.arithmetic(arithmetic.Right)
	}
}
