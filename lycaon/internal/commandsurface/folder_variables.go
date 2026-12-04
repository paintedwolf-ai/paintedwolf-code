package commandsurface

import (
	"context"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// ResolveFolderVariables parses source as a typed command program and resolves
// simple folder-variable references ($name or ${name}) whose values appear in
// vars whenever no statement in the parsed program can write that variable
// (assignment, read, for, export, unset, local, declare, eval, source, .,
// arithmetic assignment, or :=/= parameter assignment).
//
// Substitutions are applied directly at each ParameterPart's UTF-8 byte span,
// preserving surrounding quotes, pipes, redirects, and compound statement
// structure. Double-quoted occurrences are escaped for double quotes; unquoted
// occurrences are substituted only when the value has no whitespace, glob, or
// shell metacharacters, preserving Bash field splitting.
//
// If source cannot be parsed as a valid program or has no eligible
// substitutions, source is returned unchanged with changed=false.
func ResolveFolderVariables(ctx context.Context, source string, vars map[string]string) (string, bool) {
	if strings.TrimSpace(source) == "" || len(vars) == 0 || !strings.Contains(source, "$") {
		return source, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	if err != nil {
		return source, false
	}
	memory, err := toolcontract.NewProgramMemory(limits)
	if err != nil {
		return source, false
	}
	parser, err := NewProgramParser(ctx, memory)
	if err != nil {
		return source, false
	}
	defer func() { _ = parser.Close() }()
	parsed, err := parser.Parse([]byte(source), ParseOptions{SourceName: "folder-variables"})
	if err != nil {
		return source, false
	}
	defer func() { _ = parsed.Close() }()

	written, writesAny := collectWrittenVariables(parsed.plan.Statements)
	if writesAny {
		return source, false
	}
	var edits []varSpanEdit
	collectFolderVarEdits(parsed.plan.Statements, source, vars, written, written["IFS"], &edits)
	if len(edits) == 0 {
		return source, false
	}
	sort.Slice(edits, func(i, j int) bool { return edits[i].start < edits[j].start })
	var b strings.Builder
	b.Grow(len(source) + 64)
	cursor := 0
	for _, e := range edits {
		if e.start < cursor || e.end > len(source) || e.start >= e.end {
			continue
		}
		b.WriteString(source[cursor:e.start])
		b.WriteString(e.replacement)
		cursor = e.end
	}
	b.WriteString(source[cursor:])
	out := b.String()
	return out, out != source
}

type varSpanEdit struct {
	start       int
	end         int
	replacement string
}

// collectWrittenVariables inspects every typed statement in stmts and returns
// the set of variable names that any statement can write, plus writesAny=true
// when a statement (eval, source, ., or dynamic write target) can write any
// variable name.
func collectWrittenVariables(stmts []Statement) (map[string]bool, bool) {
	written := map[string]bool{}
	writesAny := false
	var walkStmts func([]Statement)
	var walkStmt func(Statement)
	var walkWord func(DeferredWord)
	var walkNodes func([]WordNode)
	var walkTest func(TestNode)
	var walkArith func(ArithmeticNode)

	markName := func(name string) {
		if name != "" {
			written[name] = true
		}
	}

	walkArith = func(n ArithmeticNode) {
		switch v := n.(type) {
		case ArithmeticOperand:
			walkWord(v.Word)
		case ArithmeticUnary:
			if v.Operator == "++" || v.Operator == "--" {
				if op, ok := v.Operand.(ArithmeticOperand); ok {
					if name, static := staticWordText(op.Word); static {
						markName(name)
					} else {
						writesAny = true
					}
				}
			}
			walkArith(v.Operand)
		case ArithmeticBinary:
			if arithmeticAssignOperators[v.Operator] {
				if op, ok := v.Left.(ArithmeticOperand); ok {
					if name, static := staticWordText(op.Word); static {
						markName(name)
					} else {
						writesAny = true
					}
				}
			}
			walkArith(v.Left)
			walkArith(v.Right)
		}
	}

	walkNodes = func(nodes []WordNode) {
		for _, node := range nodes {
			switch v := node.(type) {
			case DoubleQuotedPart:
				walkNodes(v.Parts)
			case BracePart:
				for _, alt := range v.Alternatives {
					walkWord(alt)
				}
			case ParameterPart:
				if v.Operator == "=" || v.Operator == ":=" {
					markName(v.Name)
				}
				for _, w := range v.Words() {
					walkWord(w)
				}
			case SubstitutionPart:
				walkStmts(v.Statements)
			case ArithmeticPart:
				walkArith(v.Expression)
			}
		}
	}

	walkWord = func(w DeferredWord) {
		walkNodes(w.Parts)
	}

	walkTest = func(n TestNode) {
		switch v := n.(type) {
		case TestWord:
			walkWord(v.Word)
		case UnaryPredicate:
			walkTest(v.Operand)
		case BinaryPredicate:
			walkTest(v.Left)
			walkTest(v.Right)
		case GroupedPredicate:
			walkTest(v.Expression)
		}
	}

	markDeclWords := func(words []DeferredWord, isRead bool) {
		foundVar := false
		for i := 0; i < len(words); i++ {
			text, static := staticWordText(words[i])
			if !static {
				writesAny = true
				continue
			}
			if text == "--" {
				continue
			}
			if strings.HasPrefix(text, "-") && len(text) > 1 {
				if isRead && readFlagTakesArg(text) && i+1 < len(words) {
					i++
				}
				continue
			}
			foundVar = true
			name := text
			if eq := strings.IndexByte(name, '='); eq >= 0 {
				name = name[:eq]
			}
			if br := strings.IndexByte(name, '['); br >= 0 {
				name = name[:br]
			}
			name = strings.TrimSuffix(name, "+")
			markName(name)
		}
		if isRead && !foundVar {
			markName("REPLY")
		}
	}

	walkStmt = func(stmt Statement) {
		for _, redir := range stmt.Redirects {
			walkWord(redir.Target)
			if redir.HereDocument != nil {
				walkWord(*redir.HereDocument)
			}
		}
		switch cmd := stmt.Command.(type) {
		case SimpleCommand:
			for _, a := range cmd.Assignments {
				markName(a.Name)
				if a.Index != nil {
					walkArith(a.Index)
				}
				walkWord(a.Value)
				for _, elem := range a.Array {
					walkWord(elem)
				}
			}
			for _, w := range cmd.Words {
				walkWord(w)
			}
			if len(cmd.Words) > 0 {
				name, static := staticWordText(cmd.Words[0])
				if !static {
					// A dynamic command word may dispatch eval, source, read, or export.
					writesAny = true
				} else {
					argStart := 1
					if name == "builtin" || name == "command" {
						// Skip wrapper flags to inspect the wrapped builtin name.
						for argStart < len(cmd.Words) {
							w, ok := staticWordText(cmd.Words[argStart])
							if !ok {
								writesAny = true
								name = ""
								break
							}
							if w == "--" {
								argStart++
								if argStart < len(cmd.Words) {
									if next, ok := staticWordText(cmd.Words[argStart]); ok {
										name = next
										argStart++
									} else {
										writesAny = true
										name = ""
									}
								}
								break
							}
							if strings.HasPrefix(w, "-") && len(w) > 1 {
								argStart++
								continue
							}
							name = w
							argStart++
							break
						}
					}
					switch name {
					case "eval", "source", ".":
						writesAny = true
					case "read":
						markDeclWords(cmd.Words[argStart:], true)
					case "export", "unset", "local", "declare", "typeset":
						markDeclWords(cmd.Words[argStart:], false)
					}
				}
			}
		case EnvironmentDeclaration:
			for _, a := range cmd.Assignments {
				markName(a.Name)
				walkWord(a.Value)
			}
			for _, w := range cmd.Words {
				walkWord(w)
			}
			markDeclWords(cmd.Words, false)
		case StatementGroup:
			walkStmts(cmd.Statements)
		case BinaryCommand:
			walkStmt(cmd.Left)
			walkStmt(cmd.Right)
		case Conditional:
			walkStmts(cmd.Condition)
			walkStmts(cmd.Then)
			if cmd.Else != nil {
				walkStmt(Statement{Command: *cmd.Else})
			}
		case WhileLoop:
			walkStmts(cmd.Condition)
			walkStmts(cmd.Body)
		case CaseStatement:
			walkWord(cmd.Word)
			for _, item := range cmd.Items {
				for _, pat := range item.Patterns {
					walkWord(pat)
				}
				walkStmts(item.Body)
			}
		case ForLoop:
			markName(cmd.Variable)
			for _, item := range cmd.Items {
				walkWord(item)
			}
			walkStmts(cmd.Body)
		case FunctionDeclaration:
			walkStmt(cmd.Body)
		case TestExpression:
			walkTest(cmd.Expression)
		case ArithmeticCommand:
			walkArith(cmd.Expression)
		case TrapCommand:
			walkStmts(cmd.Statements)
		case TimedCommand:
			walkStmts(cmd.Pipeline)
		}
	}

	walkStmts = func(list []Statement) {
		for _, s := range list {
			walkStmt(s)
		}
	}

	walkStmts(stmts)
	return written, writesAny
}

func readFlagTakesArg(flag string) bool {
	switch flag {
	case "-p", "-d", "-n", "-N", "-t", "-u", "-i", "-a":
		return true
	}
	return false
}

// staticWordText returns the literal text of w when w contains only literal
// and quoted parts with no expansions.
func staticWordText(w DeferredWord) (string, bool) {
	var b strings.Builder
	var walk func([]WordNode) bool
	walk = func(nodes []WordNode) bool {
		for _, node := range nodes {
			switch v := node.(type) {
			case LiteralPart:
				b.WriteString(v.Value)
			case SingleQuotedPart:
				b.WriteString(v.Value)
			case DoubleQuotedPart:
				if !walk(v.Parts) {
					return false
				}
			default:
				return false
			}
		}
		return true
	}
	if !walk(w.Parts) {
		return "", false
	}
	return b.String(), true
}

func collectFolderVarEdits(stmts []Statement, source string, vars map[string]string, written map[string]bool, ifsWritten bool, edits *[]varSpanEdit) {
	var walkStmts func([]Statement)
	var walkStmt func(Statement)
	var walkWord func(DeferredWord)
	var walkNodes func([]WordNode, bool)
	var walkTest func(TestNode)

	walkNodes = func(nodes []WordNode, inDoubleQuotes bool) {
		for _, node := range nodes {
			switch v := node.(type) {
			case DoubleQuotedPart:
				walkNodes(v.Parts, true)
			case BracePart:
				for _, alt := range v.Alternatives {
					walkWord(alt)
				}
			case ParameterPart:
				if isSimpleFolderParam(v) && !written[v.Name] {
					if val, ok := vars[v.Name]; ok && v.Span.StartByte >= 0 && v.Span.EndByte <= len(source) && v.Span.StartByte < v.Span.EndByte {
						if inDoubleQuotes {
							*edits = append(*edits, varSpanEdit{
								start:       v.Span.StartByte,
								end:         v.Span.EndByte,
								replacement: escapeForDoubleQuotes(val),
							})
						} else if !ifsWritten && safeUnquotedFolderValue(val) {
							*edits = append(*edits, varSpanEdit{
								start:       v.Span.StartByte,
								end:         v.Span.EndByte,
								replacement: val,
							})
						}
					}
					continue
				}
				for _, w := range v.Words() {
					walkNodes(w.Parts, inDoubleQuotes)
				}
			case SubstitutionPart:
				walkStmts(v.Statements)
			}
		}
	}

	walkWord = func(w DeferredWord) {
		walkNodes(w.Parts, false)
	}

	walkTest = func(n TestNode) {
		switch v := n.(type) {
		case TestWord:
			walkWord(v.Word)
		case UnaryPredicate:
			walkTest(v.Operand)
		case BinaryPredicate:
			walkTest(v.Left)
			walkTest(v.Right)
		case GroupedPredicate:
			walkTest(v.Expression)
		}
	}

	walkStmt = func(stmt Statement) {
		for _, redir := range stmt.Redirects {
			walkWord(redir.Target)
		}
		switch cmd := stmt.Command.(type) {
		case SimpleCommand:
			for _, a := range cmd.Assignments {
				walkWord(a.Value)
				for _, elem := range a.Array {
					walkWord(elem)
				}
			}
			for _, w := range cmd.Words {
				walkWord(w)
			}
		case EnvironmentDeclaration:
			for _, a := range cmd.Assignments {
				walkWord(a.Value)
			}
			for _, w := range cmd.Words {
				walkWord(w)
			}
		case StatementGroup:
			walkStmts(cmd.Statements)
		case BinaryCommand:
			walkStmt(cmd.Left)
			walkStmt(cmd.Right)
		case Conditional:
			walkStmts(cmd.Condition)
			walkStmts(cmd.Then)
			if cmd.Else != nil {
				walkStmt(Statement{Command: *cmd.Else})
			}
		case WhileLoop:
			walkStmts(cmd.Condition)
			walkStmts(cmd.Body)
		case CaseStatement:
			walkWord(cmd.Word)
			for _, item := range cmd.Items {
				for _, pat := range item.Patterns {
					walkWord(pat)
				}
				walkStmts(item.Body)
			}
		case ForLoop:
			for _, item := range cmd.Items {
				walkWord(item)
			}
			walkStmts(cmd.Body)
		case FunctionDeclaration:
			walkStmt(cmd.Body)
		case TestExpression:
			walkTest(cmd.Expression)
		case TrapCommand:
			walkStmts(cmd.Statements)
		case TimedCommand:
			walkStmts(cmd.Pipeline)
		}
	}

	walkStmts = func(list []Statement) {
		for _, s := range list {
			walkStmt(s)
		}
	}

	walkStmts(stmts)
}

func isSimpleFolderParam(p ParameterPart) bool {
	return p.Name != "" && p.Operator == "" && !p.Length && p.Subscript == "" && p.Index == nil && p.Slice == nil && p.Argument == nil && p.Replacement == nil
}

func escapeForDoubleQuotes(value string) string {
	var b strings.Builder
	b.Grow(len(value))
	for i := 0; i < len(value); i++ {
		switch value[i] {
		case '\\', '"', '$', '`':
			b.WriteByte('\\')
		}
		b.WriteByte(value[i])
	}
	return b.String()
}

// safeUnquotedFolderValue reports whether substituting value into an unquoted
// word preserves exact Bash expansion (no IFS whitespace, globbing, quoting,
// or shell operator characters).
func safeUnquotedFolderValue(value string) bool {
	if value == "" {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch c {
		case ' ', '\t', '\n', '\r', '*', '?', '[', ']', '\\', '\'', '"', '$', '`', ';', '&', '|', '(', ')', '<', '>', '{', '}', '#', '~', '!':
			return false
		}
	}
	return true
}

// FindExpandedRetiredVariable parses source as a typed command program and
// reports the first parameter expansion of a variable in retired that is not
// shadowed by an earlier write (assignment, read, for, export, unset, local,
// declare, typeset, or :=/= parameter assignment) in the same lexical scope.
// Single-quoted strings, escaped dollar signs, and quoted heredocs do not
// expand variables and are ignored.
//
// Returns the retired variable name, its source spelling (e.g. "$my_app" or
// "${my_app}"), and true when an unshadowed expansion is found.
func FindExpandedRetiredVariable(ctx context.Context, source string, retired map[string]struct{}) (name, rawRef string, found bool) {
	if strings.TrimSpace(source) == "" || len(retired) == 0 || !strings.Contains(source, "$") {
		return "", "", false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	if err != nil {
		return "", "", false
	}
	memory, err := toolcontract.NewProgramMemory(limits)
	if err != nil {
		return "", "", false
	}
	parser, err := NewProgramParser(ctx, memory)
	if err != nil {
		return "", "", false
	}
	defer func() { _ = parser.Close() }()
	parsed, err := parser.Parse([]byte(source), ParseOptions{SourceName: "retired-folder-variables"})
	if err != nil {
		return "", "", false
	}
	defer func() { _ = parsed.Close() }()

	written := map[string]bool{}
	return findRetiredInStatements(parsed.plan.Statements, source, retired, written)
}

func cloneBoolMap(m map[string]bool) map[string]bool {
	out := make(map[string]bool, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func findRetiredInStatements(stmts []Statement, source string, retired map[string]struct{}, written map[string]bool) (string, string, bool) {
	for _, stmt := range stmts {
		if name, ref, ok := findRetiredInStatement(stmt, source, retired, written); ok {
			return name, ref, true
		}
	}
	return "", "", false
}

func findRetiredInStatement(stmt Statement, source string, retired map[string]struct{}, written map[string]bool) (string, string, bool) {
	checkRedirects := func() (string, string, bool) {
		for _, redir := range stmt.Redirects {
			if name, ref, ok := findRetiredInWord(redir.Target, source, retired, written); ok {
				return name, ref, true
			}
			if redir.HereDocument != nil {
				if name, ref, ok := findRetiredInWord(*redir.HereDocument, source, retired, written); ok {
					return name, ref, true
				}
			}
		}
		return "", "", false
	}

	switch cmd := stmt.Command.(type) {
	case SimpleCommand:
		// RHS of assignments, command words, and redirects expand before
		// standalone assignments or declaration builtins update the shell scope.
		for _, a := range cmd.Assignments {
			if a.Index != nil {
				if name, ref, ok := findRetiredInArith(a.Index, source, retired, written); ok {
					return name, ref, true
				}
			}
			if name, ref, ok := findRetiredInWord(a.Value, source, retired, written); ok {
				return name, ref, true
			}
			for _, elem := range a.Array {
				if name, ref, ok := findRetiredInWord(elem, source, retired, written); ok {
					return name, ref, true
				}
			}
		}
		for _, w := range cmd.Words {
			if name, ref, ok := findRetiredInWord(w, source, retired, written); ok {
				return name, ref, true
			}
		}
		if name, ref, ok := checkRedirects(); ok {
			return name, ref, true
		}
		if len(cmd.Words) == 0 {
			for _, a := range cmd.Assignments {
				if a.Name != "" {
					written[a.Name] = true
				}
			}
		} else if cmdName, argStart, static := staticSimpleCommandName(cmd.Words); static {
			switch cmdName {
			case "read":
				markDeclaredTargets(cmd.Words[argStart:], true, written)
			case "export", "unset", "local", "declare", "typeset":
				markDeclaredTargets(cmd.Words[argStart:], false, written)
			}
		}
		return "", "", false
	case EnvironmentDeclaration:
		for _, a := range cmd.Assignments {
			if name, ref, ok := findRetiredInWord(a.Value, source, retired, written); ok {
				return name, ref, true
			}
		}
		for _, w := range cmd.Words {
			if name, ref, ok := findRetiredInWord(w, source, retired, written); ok {
				return name, ref, true
			}
		}
		if name, ref, ok := checkRedirects(); ok {
			return name, ref, true
		}
		for _, a := range cmd.Assignments {
			if a.Name != "" {
				written[a.Name] = true
			}
		}
		markDeclaredTargets(cmd.Words, false, written)
		return "", "", false
	case StatementGroup:
		if name, ref, ok := checkRedirects(); ok {
			return name, ref, true
		}
		scope := written
		if cmd.Isolated {
			scope = cloneBoolMap(written)
		}
		return findRetiredInStatements(cmd.Statements, source, retired, scope)
	case BinaryCommand:
		if name, ref, ok := checkRedirects(); ok {
			return name, ref, true
		}
		if cmd.Operator == "|" {
			if name, ref, ok := findRetiredInStatement(cmd.Left, source, retired, cloneBoolMap(written)); ok {
				return name, ref, true
			}
			return findRetiredInStatement(cmd.Right, source, retired, cloneBoolMap(written))
		}
		if name, ref, ok := findRetiredInStatement(cmd.Left, source, retired, written); ok {
			return name, ref, true
		}
		return findRetiredInStatement(cmd.Right, source, retired, written)
	case Conditional:
		if name, ref, ok := checkRedirects(); ok {
			return name, ref, true
		}
		if name, ref, ok := findRetiredInStatements(cmd.Condition, source, retired, written); ok {
			return name, ref, true
		}
		if name, ref, ok := findRetiredInStatements(cmd.Then, source, retired, cloneBoolMap(written)); ok {
			return name, ref, true
		}
		if cmd.Else != nil {
			if name, ref, ok := findRetiredInStatement(Statement{Command: *cmd.Else}, source, retired, cloneBoolMap(written)); ok {
				return name, ref, true
			}
		}
		return "", "", false
	case WhileLoop:
		if name, ref, ok := checkRedirects(); ok {
			return name, ref, true
		}
		if name, ref, ok := findRetiredInStatements(cmd.Condition, source, retired, written); ok {
			return name, ref, true
		}
		return findRetiredInStatements(cmd.Body, source, retired, cloneBoolMap(written))
	case CaseStatement:
		if name, ref, ok := checkRedirects(); ok {
			return name, ref, true
		}
		if name, ref, ok := findRetiredInWord(cmd.Word, source, retired, written); ok {
			return name, ref, true
		}
		for _, item := range cmd.Items {
			for _, pat := range item.Patterns {
				if name, ref, ok := findRetiredInWord(pat, source, retired, written); ok {
					return name, ref, true
				}
			}
			if name, ref, ok := findRetiredInStatements(item.Body, source, retired, cloneBoolMap(written)); ok {
				return name, ref, true
			}
		}
		return "", "", false
	case ForLoop:
		if name, ref, ok := checkRedirects(); ok {
			return name, ref, true
		}
		for _, item := range cmd.Items {
			if name, ref, ok := findRetiredInWord(item, source, retired, written); ok {
				return name, ref, true
			}
		}
		bodyScope := cloneBoolMap(written)
		if cmd.Variable != "" {
			bodyScope[cmd.Variable] = true
			written[cmd.Variable] = true
		}
		return findRetiredInStatements(cmd.Body, source, retired, bodyScope)
	case FunctionDeclaration:
		if name, ref, ok := checkRedirects(); ok {
			return name, ref, true
		}
		return findRetiredInStatement(cmd.Body, source, retired, cloneBoolMap(written))
	case TestExpression:
		if name, ref, ok := checkRedirects(); ok {
			return name, ref, true
		}
		return findRetiredInTest(cmd.Expression, source, retired, written)
	case ArithmeticCommand:
		if name, ref, ok := checkRedirects(); ok {
			return name, ref, true
		}
		return findRetiredInArith(cmd.Expression, source, retired, written)
	case TrapCommand:
		if name, ref, ok := checkRedirects(); ok {
			return name, ref, true
		}
		return findRetiredInStatements(cmd.Statements, source, retired, cloneBoolMap(written))
	case TimedCommand:
		if name, ref, ok := checkRedirects(); ok {
			return name, ref, true
		}
		return findRetiredInStatements(cmd.Pipeline, source, retired, cloneBoolMap(written))
	default:
		return checkRedirects()
	}
}

func staticSimpleCommandName(words []DeferredWord) (name string, argStart int, static bool) {
	if len(words) == 0 {
		return "", 0, false
	}
	name, static = staticWordText(words[0])
	if !static {
		return "", 0, false
	}
	argStart = 1
	if name == "builtin" || name == "command" {
		for argStart < len(words) {
			w, ok := staticWordText(words[argStart])
			if !ok {
				return "", 0, false
			}
			if w == "--" {
				argStart++
				if argStart < len(words) {
					next, ok := staticWordText(words[argStart])
					if !ok {
						return "", 0, false
					}
					return next, argStart + 1, true
				}
				return "", 0, false
			}
			if strings.HasPrefix(w, "-") && len(w) > 1 {
				argStart++
				continue
			}
			return w, argStart + 1, true
		}
	}
	return name, argStart, true
}

func markDeclaredTargets(words []DeferredWord, isRead bool, written map[string]bool) {
	foundVar := false
	for i := 0; i < len(words); i++ {
		text, static := staticWordText(words[i])
		if !static {
			continue
		}
		if text == "--" {
			continue
		}
		if strings.HasPrefix(text, "-") && len(text) > 1 {
			if isRead && readFlagTakesArg(text) && i+1 < len(words) {
				i++
			}
			continue
		}
		foundVar = true
		name := text
		if eq := strings.IndexByte(name, '='); eq >= 0 {
			name = name[:eq]
		}
		if br := strings.IndexByte(name, '['); br >= 0 {
			name = name[:br]
		}
		name = strings.TrimSuffix(name, "+")
		if name != "" {
			written[name] = true
		}
	}
	if isRead && !foundVar {
		written["REPLY"] = true
	}
}

func findRetiredInWord(w DeferredWord, source string, retired map[string]struct{}, written map[string]bool) (string, string, bool) {
	return findRetiredInNodes(w.Parts, source, retired, written)
}

func findRetiredInNodes(nodes []WordNode, source string, retired map[string]struct{}, written map[string]bool) (string, string, bool) {
	for _, node := range nodes {
		switch v := node.(type) {
		case DoubleQuotedPart:
			if name, ref, ok := findRetiredInNodes(v.Parts, source, retired, written); ok {
				return name, ref, true
			}
		case BracePart:
			for _, alt := range v.Alternatives {
				if name, ref, ok := findRetiredInWord(alt, source, retired, written); ok {
					return name, ref, true
				}
			}
		case ParameterPart:
			if v.Name != "" && !written[v.Name] {
				if _, isRetired := retired[v.Name]; isRetired {
					ref := "$" + v.Name
					if v.Span.StartByte >= 0 && v.Span.EndByte <= len(source) && v.Span.StartByte < v.Span.EndByte {
						ref = source[v.Span.StartByte:v.Span.EndByte]
					}
					return v.Name, ref, true
				}
			}
			for _, w := range v.Words() {
				if name, ref, ok := findRetiredInWord(w, source, retired, written); ok {
					return name, ref, true
				}
			}
			if (v.Operator == "=" || v.Operator == ":=") && v.Name != "" {
				written[v.Name] = true
			}
		case SubstitutionPart:
			if name, ref, ok := findRetiredInStatements(v.Statements, source, retired, cloneBoolMap(written)); ok {
				return name, ref, true
			}
		case ArithmeticPart:
			if name, ref, ok := findRetiredInArith(v.Expression, source, retired, written); ok {
				return name, ref, true
			}
		}
	}
	return "", "", false
}

func findRetiredInTest(n TestNode, source string, retired map[string]struct{}, written map[string]bool) (string, string, bool) {
	switch v := n.(type) {
	case TestWord:
		return findRetiredInWord(v.Word, source, retired, written)
	case UnaryPredicate:
		return findRetiredInTest(v.Operand, source, retired, written)
	case BinaryPredicate:
		if name, ref, ok := findRetiredInTest(v.Left, source, retired, written); ok {
			return name, ref, true
		}
		return findRetiredInTest(v.Right, source, retired, written)
	case GroupedPredicate:
		return findRetiredInTest(v.Expression, source, retired, written)
	}
	return "", "", false
}

func findRetiredInArith(n ArithmeticNode, source string, retired map[string]struct{}, written map[string]bool) (string, string, bool) {
	switch v := n.(type) {
	case ArithmeticOperand:
		return findRetiredInWord(v.Word, source, retired, written)
	case ArithmeticUnary:
		if name, ref, ok := findRetiredInArith(v.Operand, source, retired, written); ok {
			return name, ref, true
		}
		if v.Operator == "++" || v.Operator == "--" {
			if op, ok := v.Operand.(ArithmeticOperand); ok {
				if varName, static := staticWordText(op.Word); static && varName != "" {
					written[varName] = true
				}
			}
		}
	case ArithmeticBinary:
		if v.Operator == "=" {
			if name, ref, ok := findRetiredInArith(v.Right, source, retired, written); ok {
				return name, ref, true
			}
			if op, ok := v.Left.(ArithmeticOperand); ok {
				if varName, static := staticWordText(op.Word); static && varName != "" {
					written[varName] = true
				}
			}
			return "", "", false
		}
		if name, ref, ok := findRetiredInArith(v.Left, source, retired, written); ok {
			return name, ref, true
		}
		if name, ref, ok := findRetiredInArith(v.Right, source, retired, written); ok {
			return name, ref, true
		}
		if arithmeticAssignOperators[v.Operator] {
			if op, ok := v.Left.(ArithmeticOperand); ok {
				if varName, static := staticWordText(op.Word); static && varName != "" {
					written[varName] = true
				}
			}
		}
	}
	return "", "", false
}
