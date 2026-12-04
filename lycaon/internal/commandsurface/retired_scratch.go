package commandsurface

import (
	"bytes"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"mvdan.cc/sh/v3/syntax"
)

// RetiredScratchOperandCode is the OAR rejection code emitted when command,
// verify, or terminal_open source contains an unquoted @scratch operand
// matched by the retired v1.0.2 ResolveScratchOperands rule.
const RetiredScratchOperandCode = "COMMAND_SCRATCH_OPERAND_RETIRED"

// RetiredScratchOperand describes a word matched by the retired v1.0.2
// @scratch operand rule together with its exact $scratch successor spelling.
type RetiredScratchOperand struct {
	Word      string
	Successor string
}

// FindRetiredScratchOperand inspects command or pipeline source in args for
// any argument or file-redirect target whose unquoted start is @scratch (in
// any letter case), alone or followed by /<path>. It covers both simple
// stage commands and compound shell programs before any statement runs.
func FindRetiredScratchOperand(args map[string]any) (RetiredScratchOperand, bool) {
	if cmd, _ := args["command"].(string); strings.TrimSpace(cmd) != "" {
		return findRetiredScratchInSource(cmd)
	}
	if lines, err := pipelineLinesFromArg(args["pipeline"]); err == nil {
		for _, line := range lines {
			if found, ok := findRetiredScratchInSource(line); ok {
				return found, true
			}
		}
	}
	return RetiredScratchOperand{}, false
}

func findRetiredScratchInSource(source string) (RetiredScratchOperand, bool) {
	parser := syntax.NewParser(syntax.Variant(syntax.LangBash))
	file, err := parser.Parse(strings.NewReader(source), "")
	if err != nil {
		return RetiredScratchOperand{}, false
	}
	var match RetiredScratchOperand
	var found bool
	syntax.Walk(file, func(node syntax.Node) bool {
		if found || node == nil {
			return false
		}
		switch n := node.(type) {
		case *syntax.CallExpr:
			for _, arg := range n.Args[min(1, len(n.Args)):] {
				if m, ok := matchRetiredScratchWord(source, arg); ok {
					match, found = m, true
					return false
				}
			}
		case *syntax.Redirect:
			if isFileRedirectOp(n.Op) {
				if m, ok := matchRetiredScratchWord(source, n.Word); ok {
					match, found = m, true
					return false
				}
			}
		}
		return true
	})
	return match, found
}

func isFileRedirectOp(op syntax.RedirOperator) bool {
	switch op {
	case syntax.RdrOut, syntax.AppOut, syntax.RdrIn, syntax.RdrInOut,
		syntax.RdrClob, syntax.RdrAll, syntax.AppAll:
		return true
	default:
		return false
	}
}

func matchRetiredScratchWord(source string, word *syntax.Word) (RetiredScratchOperand, bool) {
	if word == nil || len(word.Parts) == 0 {
		return RetiredScratchOperand{}, false
	}
	// The v1.0.2 argv lexer marks a word as addressed only when its first byte
	// is an unquoted `@` (no leading quote or backslash).
	firstLit, ok := word.Parts[0].(*syntax.Lit)
	if !ok || !strings.HasPrefix(firstLit.Value, "@") {
		return RetiredScratchOperand{}, false
	}
	suffix, ok := consumeScratchLabel(source, word)
	if !ok {
		return RetiredScratchOperand{}, false
	}
	return RetiredScratchOperand{
		Word:      wordSource(source, word),
		Successor: `"$scratch"` + suffix,
	}, true
}

// consumeScratchLabel verifies that word decodes to `@scratch` (any case)
// alone or followed by `/`, and returns the exact lexical suffix starting at
// that `/` (preserving quoting, unquoted wildcards, and dynamic expansions
// without duplicating any segment).
func consumeScratchLabel(source string, word *syntax.Word) (string, bool) {
	const target = "@" + projectroot.VirtualScratchLabel
	wordEnd := word.End().Offset()
	if wordEnd > uint(len(source)) {
		return "", false
	}
	matched := 0
	for _, part := range word.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			start := p.Pos().Offset()
			val := p.Value
			for i := 0; i < len(val); {
				charStart := i
				c := val[i]
				if c == '\\' && i+1 < len(val) {
					if val[i+1] == '\n' {
						i += 2
						continue
					}
					c = val[i+1]
					i += 2
				} else {
					i++
				}
				if matched < len(target) {
					if asciiLower(c) != target[matched] {
						return "", false
					}
					matched++
					continue
				}
				if c != '/' {
					return "", false
				}
				return source[start+uint(charStart) : wordEnd], true
			}
		case *syntax.SglQuoted:
			// Opening single quote sits at p.Pos().Offset(); content starts at +1.
			contentStart := p.Pos().Offset() + 1
			val := p.Value
			for i := 0; i < len(val); i++ {
				c := val[i]
				if matched < len(target) {
					if asciiLower(c) != target[matched] {
						return "", false
					}
					matched++
					continue
				}
				if c != '/' {
					return "", false
				}
				return "'" + source[contentStart+uint(i):wordEnd], true
			}
		case *syntax.DblQuoted:
			for _, inner := range p.Parts {
				lit, ok := inner.(*syntax.Lit)
				if !ok {
					return "", false
				}
				start := lit.Pos().Offset()
				val := lit.Value
				for i := 0; i < len(val); {
					charStart := i
					c := val[i]
					if c == '\\' && i+1 < len(val) && isDoubleQuoteEscapable(val[i+1]) {
						if val[i+1] == '\n' {
							i += 2
							continue
						}
						c = val[i+1]
						i += 2
					} else {
						i++
					}
					if matched < len(target) {
						if asciiLower(c) != target[matched] {
							return "", false
						}
						matched++
						continue
					}
					if c != '/' {
						return "", false
					}
					return `"` + source[start+uint(charStart):wordEnd], true
				}
			}
		default:
			return "", false
		}
	}
	if matched == len(target) {
		return "", true
	}
	return "", false
}

func asciiLower(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		return c + ('a' - 'A')
	}
	return c
}

func isDoubleQuoteEscapable(c byte) bool {
	return c == '"' || c == '\\' || c == '$' || c == '`' || c == '\n'
}

func wordSource(source string, word *syntax.Word) string {
	start, end := word.Pos().Offset(), word.End().Offset()
	if end > start && end <= uint(len(source)) {
		return source[start:end]
	}
	var buf bytes.Buffer
	_ = syntax.NewPrinter().Print(&buf, word)
	return buf.String()
}
