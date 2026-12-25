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
	edits := collectFolderVarEdits(parsed.plan.Statements, source, vars, written, written["IFS"])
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
	WalkPlan(stmts, PlanVisitor{Command: writes.command, Part: writes.part, Arithmetic: writes.arithmetic})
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

func (vset *folderVariableWrites) arithmetic(n ArithmeticNode) {
	var target ArithmeticNode
	switch v := n.(type) {
	case ArithmeticUnary:
		if v.Operator == "++" || v.Operator == "--" {
			target = v.Operand
		}
	case ArithmeticBinary:
		if arithmeticAssignOperators[v.Operator] {
			target = v.Left
		}
	}
	if operand, ok := target.(ArithmeticOperand); ok {
		if name, static := staticWordText(operand.Word); static {
			vset.markName(name)
		} else {
			vset.writesAny = true
		}
	}
}

func (vset *folderVariableWrites) part(node WordNode, _ Place) {
	if v, ok := node.(ParameterPart); ok && (v.Operator == "=" || v.Operator == ":=") {
		vset.markName(v.Name)
	}
}

func (vset *folderVariableWrites) command(node CommandNode) {
	switch cmd := node.(type) {
	case SimpleCommand:
		vset.markAssigned(cmd.Assignments)
		if len(cmd.Words) == 0 {
			return
		}
		name, args, known := folderInspectionCommand(cmd.Words)
		switch {
		case !known, name == "eval", name == "source", name == ".":
			vset.writesAny = true
		case name == "read":
			vset.markDeclWords(args, true)
		case name == "export", name == "unset", name == "local", name == "declare", name == "typeset":
			vset.markDeclWords(args, false)
		}
	case EnvironmentDeclaration:
		vset.markAssigned(cmd.Assignments)
		vset.markDeclWords(cmd.Words, false)
	case ForLoop:
		vset.markName(cmd.Variable)
	}
}

func (vset *folderVariableWrites) markAssigned(assignments []Assignment) {
	for _, a := range assignments {
		vset.markName(a.Name)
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

// collectFolderVarEdits replaces a reference only where the value expands to
// the same fields as the reference. Anywhere else the reference stays, and a
// reader has to treat it as not known.
func collectFolderVarEdits(stmts []Statement, source string, vars map[string]string, written map[string]bool, ifsWritten bool) []varSpanEdit {
	var edits []varSpanEdit
	WalkPlan(stmts, PlanVisitor{Part: func(node WordNode, place Place) {
		v, ok := node.(ParameterPart)
		if !ok || !isSimpleFolderParam(v) || written[v.Name] {
			return
		}
		value, ok := vars[v.Name]
		if !ok || !place.takes(value) || !place.Quoted && ifsWritten {
			return
		}
		start, end := v.Span.StartByte, v.Span.EndByte
		if spelled := source[start:end]; spelled != "$"+v.Name && spelled != "${"+v.Name+"}" {
			return
		}
		if !place.Quoted && start > 0 && source[start-1] == '~' {
			return
		}
		if place.Quoted {
			value = escapeForDoubleQuotes(value)
		}
		edits = append(edits, varSpanEdit{start: start, end: end, replacement: value})
	}})
	return edits
}

// takes reports whether text put in the place expands to exactly that text.
func (p Place) takes(value string) bool {
	switch {
	case p.Embedded:
		return false
	case p.Requoted && strings.ContainsAny(value, "'\"\\$`"):
		return false
	}
	return p.Quoted || safeUnquotedFolderValue(value)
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
// brace or shell operator characters).
func safeUnquotedFolderValue(value string) bool {
	if value == "" {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch c {
		case ' ', '\t', '\n', '\r', '*', '?', '[', ']', '\\', '\'', '"', '$', '`', ';', '&', '|', '(', ')', '<', '>', '{', '}', ',', '#', '~', '!':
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

func findRetiredInStatements(stmts []Statement, source string, retired map[string]struct{}) (name, reference string, found bool) {
	WalkPlan(stmts, PlanVisitor{Part: func(node WordNode, _ Place) {
		v, ok := node.(ParameterPart)
		if !ok || found {
			return
		}
		if _, isRetired := retired[v.Name]; !isRetired {
			return
		}
		name, reference, found = v.Name, "$"+v.Name, true
		if spelled := source[v.Span.StartByte:v.Span.EndByte]; strings.HasPrefix(spelled, "$") {
			reference = spelled
		}
	}})
	return name, reference, found
}
