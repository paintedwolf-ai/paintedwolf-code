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
	writes := folderVariableWrites{written: map[string]bool{}}
	writes.walkStmts(stmts)
	return writes.written, writes.writesAny
}

type folderVariableWrites struct {
	written   map[string]bool
	writesAny bool
}

func (vset *folderVariableWrites) markName(name string) {
	if name != "" {
		vset.written[name] = true
	}
}

func (vset *folderVariableWrites) walkArith(n ArithmeticNode) {
	switch v := n.(type) {
	case ArithmeticOperand:
		vset.walkWord(v.Word)
	case ArithmeticUnary:
		if v.Operator == "++" || v.Operator == "--" {
			if op, ok := v.Operand.(ArithmeticOperand); ok {
				if name, static := staticWordText(op.Word); static {
					vset.markName(name)
				} else {
					vset.writesAny = true
				}
			}
		}
		vset.walkArith(v.Operand)
	case ArithmeticBinary:
		if arithmeticAssignOperators[v.Operator] {
			if op, ok := v.Left.(ArithmeticOperand); ok {
				if name, static := staticWordText(op.Word); static {
					vset.markName(name)
				} else {
					vset.writesAny = true
				}
			}
		}
		vset.walkArith(v.Left)
		vset.walkArith(v.Right)
	}
}

func (vset *folderVariableWrites) walkNodes(nodes []WordNode) {
	for _, node := range nodes {
		switch v := node.(type) {
		case DoubleQuotedPart:
			vset.walkNodes(v.Parts)
		case BracePart:
			for _, alt := range v.Alternatives {
				vset.walkWord(alt)
			}
		case ParameterPart:
			if v.Operator == "=" || v.Operator == ":=" {
				vset.markName(v.Name)
			}
			for _, w := range v.Words() {
				vset.walkWord(w)
			}
		case SubstitutionPart:
			vset.walkStmts(v.Statements)
		case ArithmeticPart:
			vset.walkArith(v.Expression)
		}
	}
}

func (vset *folderVariableWrites) walkWord(w DeferredWord) {
	vset.walkNodes(w.Parts)
}

func (vset *folderVariableWrites) walkTest(n TestNode) {
	switch v := n.(type) {
	case TestWord:
		vset.walkWord(v.Word)
	case UnaryPredicate:
		vset.walkTest(v.Operand)
	case BinaryPredicate:
		vset.walkTest(v.Left)
		vset.walkTest(v.Right)
	case GroupedPredicate:
		vset.walkTest(v.Expression)
	}
}

func (vset *folderVariableWrites) markDeclWords(words []DeferredWord, isRead bool) {
	foundVar := false
	for i := 0; i < len(words); i++ {
		text, static := staticWordText(words[i])
		if !static {
			vset.writesAny = true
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
		vset.markName(name)
	}
	if isRead && !foundVar {
		vset.markName("REPLY")
	}
}

func (vset *folderVariableWrites) walkStmt(stmt Statement) {
	for _, redir := range stmt.Redirects {
		vset.walkWord(redir.Target)
		if redir.HereDocument != nil {
			vset.walkWord(*redir.HereDocument)
		}
	}
	switch cmd := stmt.Command.(type) {
	case SimpleCommand:
		for _, a := range cmd.Assignments {
			vset.markName(a.Name)
			if a.Index != nil {
				vset.walkArith(a.Index)
			}
			vset.walkWord(a.Value)
			for _, elem := range a.Array {
				vset.walkWord(elem)
			}
		}
		for _, w := range cmd.Words {
			vset.walkWord(w)
		}
		if len(cmd.Words) > 0 {
			name, args, known := folderInspectionCommand(cmd.Words)
			switch {
			case !known, name == "eval", name == "source", name == ".":
				vset.writesAny = true
			case name == "read":
				vset.markDeclWords(args, true)
			case name == "export", name == "unset", name == "local", name == "declare", name == "typeset":
				vset.markDeclWords(args, false)
			}
		}
	case EnvironmentDeclaration:
		for _, a := range cmd.Assignments {
			vset.markName(a.Name)
			vset.walkWord(a.Value)
		}
		for _, w := range cmd.Words {
			vset.walkWord(w)
		}
		vset.markDeclWords(cmd.Words, false)
	case StatementGroup:
		vset.walkStmts(cmd.Statements)
	case BinaryCommand:
		vset.walkStmt(cmd.Left)
		vset.walkStmt(cmd.Right)
	case Conditional:
		vset.walkStmts(cmd.Condition)
		vset.walkStmts(cmd.Then)
		if cmd.Else != nil {
			vset.walkStmt(Statement{Command: *cmd.Else})
		}
	case WhileLoop:
		vset.walkStmts(cmd.Condition)
		vset.walkStmts(cmd.Body)
	case CaseStatement:
		vset.walkWord(cmd.Word)
		for _, item := range cmd.Items {
			for _, pat := range item.Patterns {
				vset.walkWord(pat)
			}
			vset.walkStmts(item.Body)
		}
	case ForLoop:
		vset.markName(cmd.Variable)
		for _, item := range cmd.Items {
			vset.walkWord(item)
		}
		vset.walkStmts(cmd.Body)
	case FunctionDeclaration:
		vset.walkStmt(cmd.Body)
	case TestExpression:
		vset.walkTest(cmd.Expression)
	case ArithmeticCommand:
		vset.walkArith(cmd.Expression)
	case TrapCommand:
		vset.walkStmts(cmd.Statements)
	case TimedCommand:
		vset.walkStmts(cmd.Pipeline)
	}
}

func (vset *folderVariableWrites) walkStmts(list []Statement) {
	for _, s := range list {
		vset.walkStmt(s)
	}
}

// folderInspectionCommand identifies the command whose arguments may assign variables.
func folderInspectionCommand(words []DeferredWord) (string, []DeferredWord, bool) {
	name, known := staticWordText(words[0])
	args := words[1:]
	if !known || (name != "command" && name != "builtin") {
		return name, args, known
	}
	for len(args) > 0 {
		word, ok := staticWordText(args[0])
		args = args[1:]
		if !ok {
			return "", nil, false
		}
		if word == "--" {
			if len(args) == 0 {
				break
			}
			name, known = staticWordText(args[0])
			return name, args[1:], known
		}
		if !strings.HasPrefix(word, "-") || word == "-" {
			return word, args, true
		}
	}
	return name, nil, true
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
// reports the first parameter expansion of any variable in retired. For the
// current engine run, an explicit expansion of a recorded retired spelling
// ($name, ${name...}, double-quoted, or unquoted heredoc) is reserved and
// refuses before any effect regardless of assignments, unset, export, loops,
// or short-circuit branches. Single-quoted literals, escaped dollar signs, and
// quoted heredoc bodies do not expand variables and stay literal.
//
// Returns the retired variable name, its source spelling (e.g. "$my_app" or
// "${my_app}"), and true when an expansion is found.
func FindExpandedRetiredVariable(ctx context.Context, source string, retired map[string]struct{}) (name, rawRef string, found bool) {
	if strings.TrimSpace(source) == "" || len(retired) == 0 || !strings.Contains(source, "$") {
		return "", "", false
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

	return findRetiredInStatements(parsed.plan.Statements, source, retired)
}

// ExpandsVariable reports whether source expands the shell variable name.
func ExpandsVariable(ctx context.Context, source, name string) bool {
	_, _, found := FindExpandedRetiredVariable(ctx, source, map[string]struct{}{name: {}})
	return found
}

func findRetiredInStatements(stmts []Statement, source string, retired map[string]struct{}) (string, string, bool) {
	for _, stmt := range stmts {
		if name, ref, ok := findRetiredInStatement(stmt, source, retired); ok {
			return name, ref, true
		}
	}
	return "", "", false
}

func findRetiredInStatement(stmt Statement, source string, retired map[string]struct{}) (string, string, bool) {
	for _, redir := range stmt.Redirects {
		if name, ref, ok := findRetiredInWord(redir.Target, source, retired); ok {
			return name, ref, true
		}
		if redir.HereDocument != nil {
			if name, ref, ok := findRetiredInWord(*redir.HereDocument, source, retired); ok {
				return name, ref, true
			}
		}
	}

	switch cmd := stmt.Command.(type) {
	case SimpleCommand:
		for _, a := range cmd.Assignments {
			if a.Index != nil {
				if name, ref, ok := findRetiredInArith(a.Index, source, retired); ok {
					return name, ref, true
				}
			}
			if name, ref, ok := findRetiredInWord(a.Value, source, retired); ok {
				return name, ref, true
			}
			for _, elem := range a.Array {
				if name, ref, ok := findRetiredInWord(elem, source, retired); ok {
					return name, ref, true
				}
			}
		}
		for _, w := range cmd.Words {
			if name, ref, ok := findRetiredInWord(w, source, retired); ok {
				return name, ref, true
			}
		}
	case EnvironmentDeclaration:
		for _, a := range cmd.Assignments {
			if name, ref, ok := findRetiredInWord(a.Value, source, retired); ok {
				return name, ref, true
			}
		}
		for _, w := range cmd.Words {
			if name, ref, ok := findRetiredInWord(w, source, retired); ok {
				return name, ref, true
			}
		}
	case StatementGroup:
		return findRetiredInStatements(cmd.Statements, source, retired)
	case BinaryCommand:
		if name, ref, ok := findRetiredInStatement(cmd.Left, source, retired); ok {
			return name, ref, true
		}
		return findRetiredInStatement(cmd.Right, source, retired)
	case Conditional:
		if name, ref, ok := findRetiredInStatements(cmd.Condition, source, retired); ok {
			return name, ref, true
		}
		if name, ref, ok := findRetiredInStatements(cmd.Then, source, retired); ok {
			return name, ref, true
		}
		if cmd.Else != nil {
			return findRetiredInStatement(Statement{Command: *cmd.Else}, source, retired)
		}
	case WhileLoop:
		if name, ref, ok := findRetiredInStatements(cmd.Condition, source, retired); ok {
			return name, ref, true
		}
		return findRetiredInStatements(cmd.Body, source, retired)
	case CaseStatement:
		if name, ref, ok := findRetiredInWord(cmd.Word, source, retired); ok {
			return name, ref, true
		}
		for _, item := range cmd.Items {
			for _, pat := range item.Patterns {
				if name, ref, ok := findRetiredInWord(pat, source, retired); ok {
					return name, ref, true
				}
			}
			if name, ref, ok := findRetiredInStatements(item.Body, source, retired); ok {
				return name, ref, true
			}
		}
	case ForLoop:
		for _, item := range cmd.Items {
			if name, ref, ok := findRetiredInWord(item, source, retired); ok {
				return name, ref, true
			}
		}
		return findRetiredInStatements(cmd.Body, source, retired)
	case FunctionDeclaration:
		return findRetiredInStatement(cmd.Body, source, retired)
	case TestExpression:
		return findRetiredInTest(cmd.Expression, source, retired)
	case ArithmeticCommand:
		return findRetiredInArith(cmd.Expression, source, retired)
	case TrapCommand:
		return findRetiredInStatements(cmd.Statements, source, retired)
	case TimedCommand:
		return findRetiredInStatements(cmd.Pipeline, source, retired)
	}
	return "", "", false
}

func findRetiredInWord(w DeferredWord, source string, retired map[string]struct{}) (string, string, bool) {
	return findRetiredInNodes(w.Parts, source, retired)
}

func findRetiredInNodes(nodes []WordNode, source string, retired map[string]struct{}) (string, string, bool) {
	for _, node := range nodes {
		switch v := node.(type) {
		case DoubleQuotedPart:
			if name, ref, ok := findRetiredInNodes(v.Parts, source, retired); ok {
				return name, ref, true
			}
		case BracePart:
			for _, alt := range v.Alternatives {
				if name, ref, ok := findRetiredInWord(alt, source, retired); ok {
					return name, ref, true
				}
			}
		case ParameterPart:
			if v.Name != "" {
				if _, isRetired := retired[v.Name]; isRetired {
					ref := "$" + v.Name
					if v.Span.StartByte >= 0 && v.Span.EndByte <= len(source) && v.Span.StartByte < v.Span.EndByte {
						ref = source[v.Span.StartByte:v.Span.EndByte]
					}
					return v.Name, ref, true
				}
			}
			for _, w := range v.Words() {
				if name, ref, ok := findRetiredInWord(w, source, retired); ok {
					return name, ref, true
				}
			}
		case SubstitutionPart:
			if name, ref, ok := findRetiredInStatements(v.Statements, source, retired); ok {
				return name, ref, true
			}
		case ArithmeticPart:
			if name, ref, ok := findRetiredInArith(v.Expression, source, retired); ok {
				return name, ref, true
			}
		}
	}
	return "", "", false
}

func findRetiredInTest(n TestNode, source string, retired map[string]struct{}) (string, string, bool) {
	switch v := n.(type) {
	case TestWord:
		return findRetiredInWord(v.Word, source, retired)
	case UnaryPredicate:
		return findRetiredInTest(v.Operand, source, retired)
	case BinaryPredicate:
		if name, ref, ok := findRetiredInTest(v.Left, source, retired); ok {
			return name, ref, true
		}
		return findRetiredInTest(v.Right, source, retired)
	case GroupedPredicate:
		return findRetiredInTest(v.Expression, source, retired)
	}
	return "", "", false
}

func findRetiredInArith(n ArithmeticNode, source string, retired map[string]struct{}) (string, string, bool) {
	switch v := n.(type) {
	case ArithmeticOperand:
		return findRetiredInWord(v.Word, source, retired)
	case ArithmeticUnary:
		return findRetiredInArith(v.Operand, source, retired)
	case ArithmeticBinary:
		if name, ref, ok := findRetiredInArith(v.Left, source, retired); ok {
			return name, ref, true
		}
		return findRetiredInArith(v.Right, source, retired)
	}
	return "", "", false
}
