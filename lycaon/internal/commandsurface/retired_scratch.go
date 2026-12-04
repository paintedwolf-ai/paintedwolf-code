package commandsurface

import (
	"bytes"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"mvdan.cc/sh/v3/expand"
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

	decoded, dynamicOffset, hasDynamic := decodeWordPrefix(word)
	if hasDynamic {
		// Only match a word with dynamic expansions when the static prefix
		// already completed `@scratch/`.
		if !strings.Contains(decoded, "/") {
			return RetiredScratchOperand{}, false
		}
		if area, _, ok := projectroot.SessionAddress(decoded); !ok || area != projectroot.VirtualScratchLabel {
			return RetiredScratchOperand{}, false
		}
		raw := wordSource(source, word)
		_, staticRel, _ := strings.Cut(decoded, "/")
		tailStart := dynamicOffset
		var rawDynamic string
		if end := word.End().Offset(); tailStart <= end && end <= uint(len(source)) {
			rawDynamic = source[tailStart:end]
		}
		return RetiredScratchOperand{
			Word:      raw,
			Successor: `"$scratch"/` + formatStaticSuffix(staticRel) + rawDynamic,
		}, true
	}

	area, rel, ok := projectroot.SessionAddress(decoded)
	if !ok || area != projectroot.VirtualScratchLabel {
		return RetiredScratchOperand{}, false
	}
	raw := wordSource(source, word)
	if !strings.Contains(decoded, "/") {
		return RetiredScratchOperand{
			Word:      raw,
			Successor: `"$scratch"`,
		}, true
	}
	return RetiredScratchOperand{
		Word:      raw,
		Successor: `"$scratch"/` + formatStaticSuffix(rel),
	}, true
}

// decodeWordPrefix decodes static literal, single-quoted, and double-quoted
// word segments in lexical order, stopping before the first dynamic expansion.
func decodeWordPrefix(word *syntax.Word) (decoded string, dynamicOffset uint, hasDynamic bool) {
	var b strings.Builder
	for _, part := range word.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			expand.RemoveQuotes(p.Value, expand.UnquotedText, func(piece string, _ bool) {
				b.WriteString(piece)
			})
		case *syntax.SglQuoted:
			b.WriteString(p.Value)
		case *syntax.DblQuoted:
			for _, inner := range p.Parts {
				lit, ok := inner.(*syntax.Lit)
				if !ok {
					return b.String(), p.Pos().Offset(), true
				}
				expand.RemoveQuotes(lit.Value, expand.DoubleQuotedText, func(piece string, _ bool) {
					b.WriteString(piece)
				})
			}
		default:
			return b.String(), part.Pos().Offset(), true
		}
	}
	return b.String(), 0, false
}

// formatStaticSuffix keeps safe path characters unquoted (matching `"$scratch"/notes.txt`)
// and single-quotes any path containing whitespace or shell metacharacters so
// the successor still addresses the exact same item.
func formatStaticSuffix(rel string) string {
	if rel == "" || isSafeUnquotedSuffix(rel) {
		return rel
	}
	return "'" + strings.ReplaceAll(rel, "'", `'\''`) + "'"
}

func isSafeUnquotedSuffix(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '/' || c == '.' || c == '_' || c == '-' || c == ':' || c == '+' || c == ',' || c == '@' {
			continue
		}
		return false
	}
	return true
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
