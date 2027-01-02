package commandsurface

import (
	"bytes"
	"strconv"
	"strings"

	"mvdan.cc/sh/v3/syntax"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

func (c *programCompiler) statements(stmts []*syntax.Stmt) []Statement {
	out := make([]Statement, 0, len(stmts))
	for _, s := range stmts {
		if c.err != nil {
			break
		}
		out = append(out, c.statement(s))
	}
	return out
}
func (c *programCompiler) statement(s *syntax.Stmt) Statement {
	out := Statement{SyntaxLocation: c.location(s), Negated: s.Negated, Background: s.Background}
	if s.Cmd != nil {
		out.Command = c.command(s.Cmd)
	}
	for _, r := range s.Redirs {
		out.Redirects = append(out.Redirects, c.redirect(r))
	}
	return out
}

// extent is a part of the source that no one node covers.
type extent struct{ pos, end syntax.Pos }

func (e extent) Pos() syntax.Pos { return e.pos }
func (e extent) End() syntax.Pos { return e.end }

// piped states the source of a pipe's operand. A further pipe keeps none of
// its own: its operands carry theirs.
func (c *programCompiler) piped(s *syntax.Stmt, out *Statement) {
	if inner, ok := s.Cmd.(*syntax.BinaryCmd); ok && inner.Op == syntax.Pipe && len(s.Redirs) == 0 && !s.Negated {
		return
	}
	head := extent{s.Pos(), headEnd(s)}
	texts := []string{c.text(head, head)}
	out.Head = c.span(head)
	syntax.Walk(s, func(n syntax.Node) bool {
		if r, ok := n.(*syntax.Redirect); ok && r.Hdoc != nil && !head.end.After(r.Hdoc.Pos()) {
			document := c.document(r)
			out.Documents = append(out.Documents, c.span(document))
			texts = append(texts, c.text(document, document))
		}
		return true
	})
	out.PipelineText = strings.Join(texts, "\n")
}

// headEnd is where a statement ends on its own lines: a here-document's text
// starts on the line after them.
func headEnd(s *syntax.Stmt) syntax.Pos {
	end := s.Pos()
	switch cmd := s.Cmd.(type) {
	case nil:
	case *syntax.BinaryCmd:
		end = headEnd(cmd.Y)
	case *syntax.FuncDecl:
		end = headEnd(cmd.Body)
	case *syntax.TimeClause:
		end = cmd.End()
		if cmd.Stmt != nil {
			end = headEnd(cmd.Stmt)
		}
	default:
		end = cmd.End()
	}
	for _, r := range s.Redirs {
		if word := r.Word.End(); word.After(end) {
			end = word
		}
	}
	return end
}

// document is a here-document's text and the line with its end word.
func (c *programCompiler) document(r *syntax.Redirect) extent {
	out := extent{r.Hdoc.Pos(), r.Hdoc.End()}
	word, ok := c.literal(r.Word)
	for at := int(out.pos.Offset()); ok && at < len(c.source); {
		line, _, more := bytes.Cut(c.source[at:], []byte("\n"))
		ends := line
		if r.Op == syntax.DashHdoc {
			ends = bytes.TrimLeft(line, "\t")
		}
		if string(ends) == word {
			out.end = syntax.NewPos(uint(at+len(line)), out.end.Line(), out.end.Col())
			break
		}
		if !more {
			break
		}
		at += len(line) + 1
	}
	return out
}

// text returns the source from the start of first to the end of last.
func (c *programCompiler) text(first, last syntax.Node) string {
	start, end := int(first.Pos().Offset()), int(last.End().Offset())
	if start < 0 || end > len(c.source) || start >= end {
		return ""
	}
	return string(c.source[start:end])
}

func (c *programCompiler) command(cmd syntax.Command) CommandNode {
	loc := c.location(cmd)
	switch v := cmd.(type) {
	case *syntax.CallExpr:
		if text, ok := c.trapSpans[v]; ok {
			out := TrapCommand{SyntaxLocation: loc}
			if trap := c.traps[v]; trap.file != nil {
				c.inNested(text, func() {
					prev := c.source
					c.source = trap.source
					out.Statements = c.statements(trap.file.Stmts)
					c.source = prev
				})
			}
			return out
		}
		out := SimpleCommand{SyntaxLocation: loc, Assignments: c.assignments(v.Assigns), Words: c.words(v.Args)}
		if len(v.Assigns) > 0 {
			out.AssignmentText = c.text(v.Assigns[0], v.Assigns[len(v.Assigns)-1])
		}
		return out
	case *syntax.DeclClause:
		result := EnvironmentDeclaration{SyntaxLocation: loc}
		for _, a := range v.Args {
			if a.Naked {
				if a.Value != nil {
					result.Words = append(result.Words, c.word(a.Value))
				} else {
					result.Words = append(result.Words, DeferredWord{SyntaxLocation: c.location(a), Parts: []WordNode{LiteralPart{SyntaxLocation: c.location(a.Name), Value: strings.Clone(a.Name.Value)}}})
				}
			} else {
				result.Assignments = append(result.Assignments, c.assignment(a))
			}
		}
		return result
	case *syntax.Block:
		return StatementGroup{SyntaxLocation: loc, Statements: c.statements(v.Stmts)}
	case *syntax.Subshell:
		return StatementGroup{SyntaxLocation: loc, Isolated: true, Statements: c.statements(v.Stmts)}
	case *syntax.BinaryCmd:
		out := BinaryCommand{SyntaxLocation: loc, Operator: v.Op.String(), Left: c.statement(v.X), Right: c.statement(v.Y)}
		if v.Op == syntax.Pipe {
			c.piped(v.X, &out.Left)
			c.piped(v.Y, &out.Right)
		}
		return out
	case *syntax.IfClause:
		return c.conditional(v, loc)
	case *syntax.WhileClause:
		return WhileLoop{SyntaxLocation: loc, Condition: c.statements(v.Cond), Body: c.statements(v.Do), Until: v.Until}
	case *syntax.ForClause:
		iter := v.Loop.(*syntax.WordIter)
		return ForLoop{SyntaxLocation: loc, Variable: strings.Clone(iter.Name.Value), Positional: !iter.InPos.IsValid(), Items: c.words(iter.Items), Body: c.statements(v.Do)}
	case *syntax.CaseClause:
		out := CaseStatement{SyntaxLocation: loc, Word: c.word(v.Word)}
		for _, item := range v.Items {
			out.Items = append(out.Items, CaseItem{SyntaxLocation: c.location(item), Patterns: c.words(item.Patterns), Body: c.statements(item.Stmts)})
		}
		return out
	case *syntax.FuncDecl:
		return FunctionDeclaration{SyntaxLocation: loc, Name: strings.Clone(v.Name.Value), Body: c.statement(v.Body)}
	case *syntax.TestClause:
		return TestExpression{SyntaxLocation: loc, Expression: c.test(v.X)}
	case *syntax.ArithmCmd:
		return ArithmeticCommand{SyntaxLocation: loc, Expression: c.arithmetic(v.X)}
	case *syntax.TimeClause:
		return TimedCommand{SyntaxLocation: loc, POSIX: v.PosixFormat, Pipeline: c.statements(timedStatements(v))}
	}
	c.unsupported(cmd, "supported command syntax")
	return nil
}
func (c *programCompiler) conditional(v *syntax.IfClause, loc SyntaxLocation) Conditional {
	out := Conditional{SyntaxLocation: loc, Condition: c.statements(v.Cond), Then: c.statements(v.Then)}
	if v.Else != nil {
		next := c.conditional(v.Else, c.location(v.Else))
		out.Else = &next
	}
	return out
}
func (c *programCompiler) assignments(items []*syntax.Assign) []Assignment {
	out := make([]Assignment, 0, len(items))
	for _, a := range items {
		out = append(out, c.assignment(a))
	}
	return out
}
func (c *programCompiler) assignment(a *syntax.Assign) Assignment {
	out := Assignment{SyntaxLocation: c.location(a), Name: strings.Clone(a.Name.Value), Text: c.text(a, a), Append: a.Append}
	if a.Index != nil {
		out.Index = c.arithmetic(a.Index)
	}
	if a.Value != nil {
		out.Value = c.word(a.Value)
	}
	if a.Array != nil {
		out.Array = c.words(elementWords(a.Array.Elems))
	}
	return out
}

// elementWords are an array literal's element values in order.
func elementWords(elems []*syntax.ArrayElem) []*syntax.Word {
	out := make([]*syntax.Word, len(elems))
	for i, elem := range elems {
		out[i] = elem.Value
	}
	return out
}

// timedStatements is the pipeline after time; a bare time has none.
func timedStatements(v *syntax.TimeClause) []*syntax.Stmt {
	if v.Stmt == nil {
		return nil
	}
	return []*syntax.Stmt{v.Stmt}
}
func (c *programCompiler) redirect(r *syntax.Redirect) ProgramRedirect {
	fd := -1
	if r.N != nil {
		fd, _ = strconv.Atoi(r.N.Value)
	}
	operator := r.Op
	if operator == syntax.RdrClob {
		// Without noclobber, which set refuses, >| is >.
		operator = syntax.RdrOut
	}
	out := ProgramRedirect{SyntaxLocation: c.location(r), Operator: operator.String(), Descriptor: fd, Target: c.word(r.Word)}
	if r.Hdoc != nil {
		word := c.word(r.Hdoc)
		out.HereDocument = &word
	}
	return out
}
func (c *programCompiler) words(items []*syntax.Word) []DeferredWord {
	out := make([]DeferredWord, 0, len(items))
	for _, w := range items {
		out = append(out, c.word(w))
	}
	return out
}
func (c *programCompiler) word(w *syntax.Word) DeferredWord {
	if w == nil {
		return DeferredWord{}
	}
	loc := c.location(w)
	split := c.braces.split[w]
	if split == nil {
		return DeferredWord{SyntaxLocation: loc, Parts: c.parts(w.Parts)}
	}
	outer, within := c.spanOverride, c.braceWord
	c.spanOverride, c.braceWord = &loc.Span, &braceWord{outer: outer}
	defer func() { c.spanOverride, c.braceWord = outer, within }()
	return DeferredWord{SyntaxLocation: loc, Parts: c.parts(nonEmptyParts(split.Parts))}
}

// braceWord is a word being lowered from its split parts. The braces and
// literals that splitting makes have no offsets of their own and take the
// word's span; what the program wrote inside them has its own.
type braceWord struct{ outer *toolcontract.SourceSpan }

func (c *programCompiler) parts(parts []syntax.WordPart) []WordNode {
	out := make([]WordNode, 0, len(parts))
	span, word := c.spanOverride, c.braceWord
	defer func() { c.spanOverride, c.braceWord = span, word }()
	for _, part := range parts {
		c.spanOverride, c.braceWord = span, word
		if word != nil && !madeBySplitting(part) {
			c.spanOverride, c.braceWord = word.outer, nil
		}
		loc := c.location(part)
		switch p := part.(type) {
		case *syntax.Lit:
			out = append(out, LiteralPart{SyntaxLocation: loc, Value: strings.Clone(p.Value)})
		case *syntax.SglQuoted:
			out = append(out, SingleQuotedPart{SyntaxLocation: loc, Value: strings.Clone(p.Value)})
		case *syntax.DblQuoted:
			out = append(out, DoubleQuotedPart{SyntaxLocation: loc, Parts: c.parts(p.Parts)})
		case *syntax.ParamExp:
			out = append(out, c.parameter(p, loc))
		case *syntax.ArithmExp:
			out = append(out, ArithmeticPart{SyntaxLocation: loc, Expression: c.arithmetic(p.X)})
		case *syntax.CmdSubst:
			out = append(out, SubstitutionPart{SyntaxLocation: loc, Backquotes: p.Backquotes, Statements: c.statements(p.Stmts)})
		case *syntax.ProcSubst:
			out = append(out, SubstitutionPart{SyntaxLocation: loc, Operator: p.Op.String(), Statements: c.statements(p.Stmts)})
		case *syntax.BraceExp:
			out = append(out, c.brace(p, loc))
		}
	}
	return out
}

func madeBySplitting(part syntax.WordPart) bool {
	switch part.(type) {
	case *syntax.Lit, *syntax.BraceExp:
		return true
	}
	return false
}

func (c *programCompiler) parameter(p *syntax.ParamExp, loc SyntaxLocation) ParameterPart {
	out := ParameterPart{SyntaxLocation: loc, Name: strings.Clone(p.Param.Value), Length: p.Length}
	if p.Index != nil {
		if sym := subscriptAllSymbol(p.Index); sym != "" {
			out.Subscript = sym
		} else {
			out.Index = c.arithmetic(p.Index)
		}
	}
	operand := func(w *syntax.Word) *DeferredWord {
		word := c.word(w)
		if w == nil {
			word.SyntaxLocation = loc
		}
		return &word
	}
	switch {
	case p.Slice != nil:
		out.Slice = &ParameterSlice{
			Offset: c.arithmetic(p.Slice.Offset),
			Length: c.arithmetic(p.Slice.Length),
		}
	case p.Exp != nil:
		out.Operator = p.Exp.Op.String()
		if p.Exp.Word != nil || parameterNeedsWord(out.Operator) {
			out.Argument = operand(p.Exp.Word)
		}
	case p.Repl != nil:
		out.Operator = "/"
		if p.Repl.All {
			out.Operator = "//"
		}
		pattern := operand(p.Repl.Orig)
		if anchor, rest, ok := replacementAnchor(pattern.Parts); ok && !p.Repl.All {
			out.Operator += anchor
			pattern.Parts = rest
		}
		out.Argument, out.Replacement = pattern, operand(p.Repl.With)
	}
	return out
}

// parameterNeedsWord reports operators whose absent word is an empty word.
func parameterNeedsWord(operator string) bool {
	switch operator {
	case "^", "^^", ",", ",,":
		return false
	}
	return true
}

// replacementAnchor splits an unquoted leading # or % from a replacement
// pattern, which anchors the match at the start or end of the value.
func replacementAnchor(parts []WordNode) (string, []WordNode, bool) {
	if len(parts) == 0 {
		return "", parts, false
	}
	literal, ok := parts[0].(LiteralPart)
	if !ok || literal.Value == "" || (literal.Value[0] != '#' && literal.Value[0] != '%') {
		return "", parts, false
	}
	anchor := literal.Value[:1]
	rest := append([]WordNode(nil), parts...)
	if literal.Value == anchor {
		rest = rest[1:]
	} else {
		literal.Value = literal.Value[1:]
		rest[0] = literal
	}
	return anchor, rest, true
}

func (c *programCompiler) test(t syntax.TestExpr) TestNode {
	switch v := t.(type) {
	case *syntax.Word:
		return TestWord{Word: c.word(v)}
	case *syntax.UnaryTest:
		return UnaryPredicate{SyntaxLocation: c.location(v), Operator: v.Op.String(), Operand: c.test(v.X)}
	case *syntax.BinaryTest:
		return BinaryPredicate{SyntaxLocation: c.location(v), Operator: v.Op.String(), Left: c.test(v.X), Right: c.test(v.Y)}
	case *syntax.ParenTest:
		return GroupedPredicate{SyntaxLocation: c.location(v), Expression: c.test(v.X)}
	}
	c.unsupported(t, "a supported test expression")
	return nil
}
