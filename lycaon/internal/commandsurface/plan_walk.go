package commandsurface

import (
	"context"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// StaticInputFiles returns the statically known paths read by input redirects
// and source commands in a command program.
func StaticInputFiles(ctx context.Context, source string) []string {
	if strings.TrimSpace(source) == "" {
		return nil
	}
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	if err != nil {
		return nil
	}
	memory, err := toolcontract.NewProgramMemory(limits)
	if err != nil {
		return nil
	}
	parser, err := NewProgramParser(ctx, memory)
	if err != nil {
		return nil
	}
	defer func() { _ = parser.Close() }()
	parsed, err := parser.Parse([]byte(source), ParseOptions{SourceName: "approval-inputs"})
	if err != nil {
		return nil
	}
	defer func() { _ = parsed.Close() }()
	var files []string
	add := func(path string) {
		if path != "" && !slices.Contains(files, path) {
			files = append(files, path)
		}
	}
	WalkPlan(parsed.plan.Statements, PlanVisitor{
		Redirect: func(r ProgramRedirect) {
			if r.Operator == "<" {
				if text, ok := StaticWordText(r.Target); ok {
					add(text)
				}
			}
		},
		Command: func(cmd CommandNode) {
			simple, ok := cmd.(SimpleCommand)
			if !ok || len(simple.Words) < 2 {
				return
			}
			head, ok := StaticWordText(simple.Words[0])
			if !ok || (head != "source" && head != ".") {
				return
			}
			if text, ok := StaticWordText(simple.Words[1]); ok {
				add(text)
			}
		},
	})
	return files
}

// PlanVisitor receives what a walk over a plan comes to. A nil function skips
// its kind; what the kind holds is walked all the same.
type PlanVisitor struct {
	// Statement, Redirect, Part and Arithmetic come before what they hold.
	Statement  func(Statement)
	Redirect   func(ProgramRedirect)
	Part       func(WordNode, Place)
	Arithmetic func(ArithmeticNode)
	// Command comes after the words and statements it holds.
	Command func(CommandNode)
	// Simple comes with Command, together with the statement whose redirects the
	// command has.
	Simple func(Statement, SimpleCommand)
	// Apart walks a part whose changes to the shell the commands written after
	// it do not see: a subshell, a side of a pipeline, a background statement, a
	// substitution, or a body that only runs when it is called.
	Apart func(walk func())
}

// Place says what surrounds a part of a word in the source.
type Place struct {
	// Quoted parts stand between double quotes.
	Quoted bool
	// Embedded parts stand in ${...}, in arithmetic or in a here-document, where
	// text has a syntax other than a word's.
	Embedded bool
	// Requoted parts belong to a program held in the text of a trap or in
	// backquotes, which the shell unquotes once more.
	Requoted bool
}

// WalkPlan visits everything in the statements at any depth: whatever can hold
// a command is entered. The order is the source's, except that the redirects of
// a statement come before its command.
func WalkPlan(statements []Statement, visitor PlanVisitor) {
	planWalker{PlanVisitor: visitor}.statements(statements)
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

// WalkWordNodes visits every WordNode anywhere in stmts, including redirects,
// here-documents, assignments, tests, arithmetic, and nested substitutions.
func WalkWordNodes(stmts []Statement, visit func(WordNode)) {
	if visit == nil {
		return
	}
	WalkPlan(stmts, PlanVisitor{Part: func(node WordNode, _ Place) {
		visit(node)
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

type planWalker struct {
	PlanVisitor
	requoted bool
}

func (w planWalker) statements(list []Statement) {
	for _, s := range list {
		w.statement(s)
	}
}

func (w planWalker) apart(walk func()) {
	if w.Apart == nil {
		walk()
		return
	}
	w.Apart(walk)
}

func (w planWalker) statement(s Statement) {
	if s.Background {
		w.apart(func() { w.statementParts(s) })
		return
	}
	w.statementParts(s)
}

func (w planWalker) statementParts(s Statement) {
	if w.Statement != nil {
		w.Statement(s)
	}
	for _, redirect := range s.Redirects {
		if w.Redirect != nil {
			w.Redirect(redirect)
		}
		w.word(redirect.Target)
		if redirect.HereDocument != nil {
			w.parts(redirect.HereDocument.Parts, Place{Embedded: true})
		}
	}
	w.command(s, s.Command)
}

func (w planWalker) command(stmt Statement, node CommandNode) {
	switch command := node.(type) {
	case SimpleCommand:
		w.assignments(command.Assignments)
		w.words(command.Words)
		if w.Simple != nil {
			w.Simple(stmt, command)
		}
	case EnvironmentDeclaration:
		w.assignments(command.Assignments)
		w.words(command.Words)
	case StatementGroup:
		if command.Isolated {
			w.apart(func() { w.statements(command.Statements) })
		} else {
			w.statements(command.Statements)
		}
	case BinaryCommand:
		if command.Operator == "|" || command.Operator == "|&" {
			w.apart(func() { w.statement(command.Left) })
			w.apart(func() { w.statement(command.Right) })
		} else {
			w.statement(command.Left)
			w.statement(command.Right)
		}
	case Conditional:
		w.statements(command.Condition)
		w.statements(command.Then)
		if command.Else != nil {
			w.command(stmt, *command.Else)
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
		w.apart(func() { w.statement(command.Body) })
	case TestExpression:
		w.test(command.Expression)
	case ArithmeticCommand:
		w.arithmetic(command.Expression)
	case TrapCommand:
		w.apart(func() { w.requote().statements(command.Statements) })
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

func (w planWalker) word(word DeferredWord) { w.parts(word.Parts, Place{}) }

func (w planWalker) requote() planWalker {
	w.requoted = true
	return w
}

func (w planWalker) parts(nodes []WordNode, place Place) {
	place.Requoted = w.requoted
	for _, node := range nodes {
		if w.Part != nil {
			w.Part(node, place)
		}
		switch part := node.(type) {
		case DoubleQuotedPart:
			w.parts(part.Parts, Place{Quoted: true, Embedded: place.Embedded})
		case BracePart:
			w.words(part.Alternatives)
		case ParameterPart:
			w.arithmetic(part.Index)
			if part.Slice != nil {
				w.arithmetic(part.Slice.Offset)
				w.arithmetic(part.Slice.Length)
			}
			if part.Argument != nil {
				w.parts(part.Argument.Parts, Place{Quoted: place.Quoted, Embedded: true})
			}
			if part.Replacement != nil {
				w.parts(part.Replacement.Parts, Place{Quoted: place.Quoted, Embedded: true})
			}
		case SubstitutionPart:
			held := w
			if part.Backquotes {
				held = w.requote()
			}
			w.apart(func() { held.statements(part.Statements) })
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
		w.parts(arithmetic.Word.Parts, Place{Embedded: true})
	case ArithmeticUnary:
		w.arithmetic(arithmetic.Operand)
	case ArithmeticBinary:
		w.arithmetic(arithmetic.Left)
		w.arithmetic(arithmetic.Right)
	}
}
