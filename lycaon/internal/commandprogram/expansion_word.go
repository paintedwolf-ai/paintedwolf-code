package commandprogram

import (
	"context"
	"strconv"
	"strings"
	"unicode/utf8"

	"mvdan.cc/sh/v3/expand"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// expansionPiece is expanded text with its quotation. Quoted text is never
// split and is literal in a pattern.
type expansionPiece struct {
	text   string
	quoted bool
	subst  *ProcessSubstitution
	unset  *UnsetExpansion
}

// pieceBytes conservatively covers one piece record and its slice growth.
const pieceBytes = 48

type documentText struct{ literal, stripTabs, lineStart bool }

// expansionRun is the working state of one word. Fields mode assembles fields
// using IFS to split unquoted expansion output. Scalar and pattern
// modes keep one value.
type expansionRun struct {
	ctx                     context.Context
	expander                *WordExpander
	scope                   ExpansionScope
	span                    toolcontract.SourceSpan
	mode                    expansionMode
	document                *documentText
	allowArithmeticMutation bool

	assembly fieldAssembly
	charged  int64
	releases []func()
}

func (r *expansionRun) word(ctx context.Context, parts []commandsurface.WordNode, splitLiterals bool) error {
	for i, part := range parts {
		if err := ctx.Err(); err != nil {
			return err
		}
		var err error
		switch part := part.(type) {
		case commandsurface.LiteralPart:
			err = r.literalPart(ctx, r.stated(part.Value), i == 0, splitLiterals)
		case commandsurface.SingleQuotedPart:
			err = r.assembly.add(r.stated(part.Value), true)
		case commandsurface.DoubleQuotedPart:
			err = r.double(ctx, part)
		case commandsurface.ParameterPart:
			err = r.parameter(ctx, part, r.document != nil)
		case commandsurface.ArithmeticPart:
			err = r.arithmetic(ctx, part, r.document != nil)
		case commandsurface.SubstitutionPart:
			err = r.substitution(ctx, part, r.document != nil)
		default:
			err = &ExpansionError{Code: policycode.CommandSyntaxUnsupported, Span: r.span, Expected: "a version 1 word part"}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (r *expansionRun) stated(text string) string {
	if scope, ok := r.scope.(interface{ StatedText(string) string }); ok {
		return scope.StatedText(text)
	}
	return text
}

func (r *expansionRun) literalPart(ctx context.Context, text string, first, splitLiterals bool) error {
	if r.document != nil {
		return r.documentLiteral(ctx, text)
	}
	if first && strings.HasPrefix(text, "~") && len(text) > 1 && text[1] != '/' {
		// Admission refuses a written ~user; a brace word can still form one.
		return &ExpansionError{Code: policycode.CommandSyntaxUnsupported, Span: r.span, Expected: "quoted literal paths or invocation-local variables; no named-user lookup"}
	}
	if first && strings.HasPrefix(text, "~") {
		if home, set := r.scope.Variable("HOME"); set {
			if err := r.assembly.add(home, true); err != nil {
				return err
			}
			text = text[1:]
		}
	}
	return r.literal(ctx, text, expand.UnquotedText, splitLiterals)
}

// literal applies the selected quote removal. Escaped text is quoted.
func (r *expansionRun) literal(ctx context.Context, text string, quote expand.QuoteContext, splitLiterals bool) error {
	var err error
	expand.RemoveQuotes(text, quote, func(piece string, escaped bool) {
		if err != nil || piece == "" {
			return
		}
		quoted := escaped || quote != expand.UnquotedText
		if !splitLiterals && !quoted {
			// IFS splits expansion output. Literal text still participates in globbing.
			err = r.assembly.add(piece, HoldsSecretMark(piece))
			return
		}
		err = r.emit(ctx, piece, quoted)
	})
	return err
}

func (r *expansionRun) documentLiteral(ctx context.Context, text string) error {
	d := r.document
	if d.stripTabs {
		if err := r.charge(ctx, int64(len(text))); err != nil {
			return err
		}
		var stripped strings.Builder
		stripped.Grow(len(text))
		for i := 0; i < len(text); i++ {
			if d.lineStart && text[i] == '\t' {
				continue
			}
			d.lineStart = text[i] == '\n'
			stripped.WriteByte(text[i])
		}
		text = stripped.String()
	}
	if d.literal {
		return r.assembly.add(text, true)
	}
	return r.literal(ctx, text, expand.HereDocumentText, false)
}

func (r *expansionRun) double(ctx context.Context, part commandsurface.DoubleQuotedPart) error {
	if !r.onlyAtExpansions(part.Parts) {
		r.assembly.present = true
	}
	for _, inner := range part.Parts {
		var err error
		switch inner := inner.(type) {
		case commandsurface.LiteralPart:
			err = r.literal(ctx, r.stated(inner.Value), expand.DoubleQuotedText, false)
		case commandsurface.ParameterPart:
			err = r.parameter(ctx, inner, true)
		case commandsurface.ArithmeticPart:
			err = r.arithmetic(ctx, inner, true)
		case commandsurface.SubstitutionPart:
			err = r.substitution(ctx, inner, true)
		default:
			err = &ExpansionError{Code: policycode.CommandSyntaxUnsupported, Span: r.span, Expected: "a version 1 double-quoted part"}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// onlyAtExpansions reports double-quoted parts consisting solely of @ or
// array[@] element expansions (with or without slices). In fields mode,
// emitElements marks a field present only when at least one element is emitted,
// so empty expansions and empty slices produce zero arguments.
func (r *expansionRun) onlyAtExpansions(parts []commandsurface.WordNode) bool {
	if r.mode != modeFields || len(parts) == 0 {
		return false
	}
	for _, part := range parts {
		p, ok := part.(commandsurface.ParameterPart)
		if !ok || p.Length || p.Operator != "" {
			return false
		}
		if !((p.Name == "@" && p.Subscript == "" && p.Index == nil) || p.Subscript == "@") {
			return false
		}
	}
	return true
}

func checkSecretLoadError(scope ExpansionScope, span toolcontract.SourceSpan) error {
	var err error
	switch s := scope.(type) {
	case frameScope:
		if s.frame != nil && s.frame.state != nil && s.frame.state.vars != nil {
			err = s.frame.state.vars.SecretLoadError()
		}
	case *Variables:
		err = s.SecretLoadError()
	}
	if err != nil {
		return &ExpansionError{Code: policycode.SecretStoreUnavailable, Span: span, Expected: err.Error()}
	}
	return nil
}

func (r *expansionRun) parameter(ctx context.Context, part commandsurface.ParameterPart, quoted bool) error {
	if part.Operator != "" {
		return r.operated(ctx, part, quoted)
	}
	if (part.Name == "@" || part.Name == "*") && !part.Length {
		return r.emitElements(r.scope.Positional(), nil, nil, part.Name, quoted, part.Slice, true, part.Span)
	}
	if part.Subscript == "@" || part.Subscript == "*" {
		if !part.Length {
			if err := r.unbound(part); err != nil {
				return err
			}
			elems, _ := scopeArrayElements(r.scope, part.Name)
			return r.emitElements(elems, scopeArrayElementKeys(r.scope, part.Name), r.scope.ElementFolders(part.Name), part.Subscript, quoted, part.Slice, false, part.Span)
		}
		elems, _ := scopeArrayElements(r.scope, part.Name)
		return r.emit(ctx, strconv.Itoa(len(elems)), quoted)
	}
	if err := r.unbound(part); err != nil {
		return err
	}
	if part.Index == nil && part.Subscript == "" && !part.Length && part.Slice == nil && VariableName(part.Name) {
		_, set := r.scope.Variable(part.Name)
		if err := checkSecretLoadError(r.scope, part.Span); err != nil {
			return err
		}
		missing := part.Name
		if set {
			missing = r.scope.MissingFolder(part.Name, 0)
		}
		if missing != "" {
			if err := r.assembly.recordUnset(missing, part.Span); err != nil {
				return err
			}
		}
	}
	value, err := r.resolveParameterValue(part, true)
	if err != nil {
		return err
	}
	if err := checkSecretLoadError(r.scope, part.Span); err != nil {
		return err
	}
	if part.Slice != nil {
		if HoldsSecretMark(value) {
			return opaqueSecretError(part.Span, part.Name, "slice")
		}
		value, err = r.sliceString(value, part.Slice, part.Span)
		if err != nil {
			return err
		}
	}
	if part.Length && part.Name != "@" && part.Name != "*" {
		if HoldsSecretMark(value) {
			return opaqueSecretError(part.Span, part.Name, "length")
		}
		value = strconv.Itoa(utf8.RuneCountInString(value))
	}
	return r.emit(ctx, value, quoted)
}

func scopePipeStatuses(scope ExpansionScope) []string {
	var raw []int
	if ps, ok := scope.(interface{ PipeStatus() []int }); ok {
		raw = ps.PipeStatus()
	}
	if len(raw) == 0 {
		raw = []int{scope.LastStatus()}
	}
	out := make([]string, len(raw))
	for i, status := range raw {
		out[i] = strconv.Itoa(status)
	}
	return out
}

// parameterValue reads one parameter; @ and * reach it only as ${#@} and ${#*}.
func parameterValue(scope ExpansionScope, part commandsurface.ParameterPart) (string, error) {
	switch name := part.Name; {
	case name == "@" || name == "*" || name == "#":
		return strconv.Itoa(len(scope.Positional())), nil
	case name == "PIPESTATUS[@]" || name == "PIPESTATUS[*]":
		return strconv.Itoa(len(scopePipeStatuses(scope))), nil
	case name == "PIPESTATUS":
		return scopePipeStatuses(scope)[0], nil
	case strings.HasPrefix(name, "PIPESTATUS[") && strings.HasSuffix(name, "]"):
		statuses := scopePipeStatuses(scope)
		index, valid := parameterIndex(name[len("PIPESTATUS["):len(name)-1], len(statuses)-1)
		if !valid {
			return "", nil
		}
		return statuses[index], nil
	case name == "?":
		return strconv.Itoa(scope.LastStatus()), nil
	case name == "!":
		job, _ := scope.LastBackground()
		return job, nil
	case name == "0":
		return scope.ProgramName(), nil
	case positionalName(name):
		positional := scope.Positional()
		index, valid := parameterIndex(name, len(positional))
		if !valid || index == 0 {
			return "", nil
		}
		return positional[index-1], nil
	case VariableName(name):
		value, _ := scope.Variable(name)
		return value, nil
	}
	return "", &ExpansionError{Code: policycode.CommandSyntaxUnsupported, Span: part.Span, Expected: "invocation variables and supported positional/status parameters"}
}

func positionalName(name string) bool {
	if name == "" || name[0] < '1' || name[0] > '9' {
		return false
	}
	for i := 1; i < len(name); i++ {
		if name[i] < '0' || name[i] > '9' {
			return false
		}
	}
	return true
}

func (r *expansionRun) substitution(ctx context.Context, part commandsurface.SubstitutionPart, quoted bool) error {
	if part.Operator == "<(" || part.Operator == ">(" {
		//nolint:contextcheck // expansionRun carries the expansion context for process substitution.
		subst, err := r.expander.processSubstitute(r, part)
		if err != nil {
			return err
		}
		return r.assembly.addSubstitution(subst)
	}
	output, err := r.expander.substitute(ctx, r, part)
	if err != nil {
		return err
	}
	return r.emit(ctx, output, quoted)
}

// emit adds expansion output. Unquoted output splits in fields mode.
func (r *expansionRun) emit(ctx context.Context, value string, quoted bool) error {
	if r.document != nil {
		r.document.lineStart = false
	}
	marked := HoldsSecretMark(value)
	if quoted || r.mode != modeFields {
		// In a pattern the characters of an unquoted value count, a secret's too.
		return r.assembly.add(value, quoted || marked && r.mode != modePattern)
	}
	if marked && strings.Trim(r.assembly.ifs, defaultIFS) != "" {
		// The value may hold the separator.
		return opaqueSecretError(r.span, "", "split")
	}
	return r.assembly.split(value)
}

func (r *expansionRun) join(ctx context.Context, pieces []expansionPiece, maximum int64, id string) (string, error) {
	if len(pieces) == 1 {
		if size := int64(len(pieces[0].text)); size > maximum {
			return "", r.expander.limits.exceeded(id, size, r.span)
		}
		return pieces[0].text, nil
	}
	var size int64
	for _, piece := range pieces {
		size += int64(len(piece.text))
	}
	if size > maximum {
		return "", r.expander.limits.exceeded(id, size, r.span)
	}
	if err := r.charge(ctx, size); err != nil {
		return "", err
	}
	var value strings.Builder
	value.Grow(int(size))
	for _, piece := range pieces {
		value.WriteString(piece.text)
	}
	return value.String(), nil
}

// unbound refuses an unset variable or positional parameter under set -u.
func (r *expansionRun) unbound(part commandsurface.ParameterPart) error {
	if part.Index != nil {
		// Validate non-negative subscript even when nounset is off.
		set, err := r.unboundIndexed(part)
		if err != nil {
			return err
		}
		if scope, ok := r.scope.(interface{ Nounset() bool }); ok && scope.Nounset() && !part.Length && !set {
			return invalidValue(part.Span, part.Name+": unbound variable")
		}
		return nil
	}
	scope, ok := r.scope.(interface{ Nounset() bool })
	if !ok || !scope.Nounset() || part.Length {
		return nil
	}
	set := true
	switch {
	case part.Subscript == "@" || part.Subscript == "*":
		_, set = scopeArrayElements(r.scope, part.Name)
	case part.Name == "PIPESTATUS":
		set = true
	case VariableName(part.Name):
		_, set = r.scope.Variable(part.Name)
		if err := checkSecretLoadError(r.scope, part.Span); err != nil {
			return err
		}
	case positionalName(part.Name):
		index, err := strconv.Atoi(part.Name)
		set = err == nil && index <= len(r.scope.Positional())
	}
	if set {
		return nil
	}
	return invalidValue(part.Span, part.Name+": unbound variable")
}

// parameterIndex bounds a decimal index before arithmetic; very large indexes
// name unset parameters without overflowing a machine integer.
func parameterIndex(name string, maximum int) (int, bool) {
	if name == "" || maximum < 0 {
		return 0, false
	}
	value := 0
	for _, c := range name {
		if c < '0' || c > '9' {
			return 0, false
		}
		digit := int(c - '0')
		if value > maximum/10 || value == maximum/10 && digit > maximum%10 {
			return 0, false
		}
		value = value*10 + digit
	}
	return value, true
}
