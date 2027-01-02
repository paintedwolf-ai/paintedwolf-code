package search

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/textsearch"
	"github.com/lycaon/lycaon/internal/tools"
)

type rtExprKind int

const (
	rtExprSymbol rtExprKind = iota
	rtExprString
	rtExprInt
	rtExprBool
	rtExprRegex
	rtExprList
)

type rtExpr struct {
	Kind      rtExprKind
	Start     int
	Str       string
	Int       int64
	Bool      bool
	Regex     textsearch.PosixRegex
	RegexFold bool
	List      []*rtExpr
}

// readtagsExprLimits bounds one expression before growth. Nothing in the
// language repeats, so its size also bounds the work for a tag.
type readtagsExprLimits struct {
	MaxInputBytes  int
	MaxDepth       int
	MaxNodes       int
	MaxTokenBytes  int
	MaxStringBytes int
	MaxRegexBytes  int
}

func defaultReadtagsExprLimits() readtagsExprLimits {
	return readtagsExprLimits{
		MaxInputBytes:  32 << 10,
		MaxDepth:       64,
		MaxNodes:       2048,
		MaxTokenBytes:  4096,
		MaxStringBytes: 4096,
		MaxRegexBytes:  4096,
	}
}

type rtExprParseError struct {
	Offset int
	Detail string
}

func (e *rtExprParseError) Error() string {
	return fmt.Sprintf("%s (byte %d)", e.Detail, e.Offset)
}

type rtListFrame struct {
	start int
	items []*rtExpr
}

// parseReadtagsExpr reads the first expression in src; what follows it is not
// read. It keeps an explicit list stack and enforces every size limit before
// growth.
func parseReadtagsExpr(src string, lim readtagsExprLimits, ledger *rtMemoryLedger) (*rtExpr, error) {
	if lim.MaxInputBytes > 0 && len(src) > lim.MaxInputBytes {
		return nil, tools.CommandLimitExceeded("readtags_expr_input_bytes", int64(lim.MaxInputBytes), int64(len(src)))
	}
	if err := ledger.reserveHeld(int64(len(src))); err != nil {
		return nil, err
	}

	var stack []*rtListFrame
	nodes := 0
	for pos := skipRTBlank(src, 0); pos < len(src); pos = skipRTBlank(src, pos) {
		var (
			node *rtExpr
			err  error
		)
		switch src[pos] {
		case '(':
			depth := len(stack) + 1
			if lim.MaxDepth > 0 && depth > lim.MaxDepth {
				return nil, tools.CommandLimitExceeded("readtags_expr_depth", int64(lim.MaxDepth), int64(depth))
			}
			stack = append(stack, &rtListFrame{start: pos})
			pos++
			continue
		case ')':
			if len(stack) == 0 {
				return nil, &rtExprParseError{Offset: pos, Detail: "unexpected closing parenthesis"}
			}
			frame := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			pos++
			node = &rtExpr{Kind: rtExprList, Start: frame.start, List: frame.items}
		case '"':
			node, pos, err = scanRTString(src, pos, lim)
		default:
			if strings.HasPrefix(src[pos:], "#/") {
				node, pos, err = scanRTRegex(src, pos, lim)
			} else {
				node, pos, err = scanRTAtom(src, pos, lim)
			}
		}
		if err != nil {
			return nil, err
		}
		nodes++
		if lim.MaxNodes > 0 && nodes > lim.MaxNodes {
			return nil, tools.CommandLimitExceeded("readtags_expr_nodes", int64(lim.MaxNodes), int64(nodes))
		}
		if err := ledger.reserveHeld(64 + int64(len(node.Str))); err != nil {
			return nil, err
		}
		if len(stack) == 0 {
			return node, nil
		}
		top := stack[len(stack)-1]
		top.items = append(top.items, node)
	}
	if len(stack) > 0 {
		return nil, &rtExprParseError{Offset: stack[len(stack)-1].start, Detail: "unterminated list"}
	}
	return nil, &rtExprParseError{Detail: "empty expression"}
}

// skipRTBlank returns the offset of the next token at or after pos.
func skipRTBlank(src string, pos int) int {
	for pos < len(src) {
		switch src[pos] {
		case ' ', '\t', '\r', '\n', '\f', '\v':
			pos++
		case ';':
			end := strings.IndexByte(src[pos:], '\n')
			if end < 0 {
				return len(src)
			}
			pos += end
		default:
			return pos
		}
	}
	return pos
}

func scanRTString(src string, start int, lim readtagsExprLimits) (*rtExpr, int, error) {
	pos := start + 1
	n := len(src)
	var b strings.Builder
	for pos < n {
		c := src[pos]
		if c == '"' {
			pos++
			return &rtExpr{Kind: rtExprString, Start: start, Str: b.String()}, pos, nil
		}
		if c == '\\' {
			pos++
			if pos >= n {
				return nil, pos, &rtExprParseError{Offset: start, Detail: "unterminated string escape"}
			}
			var out byte
			switch src[pos] {
			case 'n':
				out = '\n'
			case 't':
				out = '\t'
			case 'r':
				out = '\r'
			case 'f':
				out = '\f'
			default:
				out = src[pos]
			}
			if lim.MaxStringBytes > 0 && b.Len()+1 > lim.MaxStringBytes {
				return nil, pos, tools.CommandLimitExceeded("readtags_expr_string_bytes", int64(lim.MaxStringBytes), int64(b.Len()+1))
			}
			b.WriteByte(out)
			pos++
			continue
		}
		if lim.MaxStringBytes > 0 && b.Len()+1 > lim.MaxStringBytes {
			return nil, pos, tools.CommandLimitExceeded("readtags_expr_string_bytes", int64(lim.MaxStringBytes), int64(b.Len()+1))
		}
		b.WriteByte(c)
		pos++
	}
	return nil, pos, &rtExprParseError{Offset: start, Detail: "unterminated string literal"}
}

// scanRTRegex reads #/ERE/ or #/ERE/i. Only an escaped slash loses its
// backslash; every other escape belongs to the pattern.
func scanRTRegex(src string, start int, lim readtagsExprLimits) (*rtExpr, int, error) {
	var b strings.Builder
	for pos := start + 2; pos < len(src); pos++ {
		if src[pos] == '/' {
			pos++
			fold := pos < len(src) && src[pos] == 'i'
			if fold {
				pos++
			}
			return &rtExpr{Kind: rtExprRegex, Start: start, Str: b.String(), RegexFold: fold}, pos, nil
		}
		if src[pos] == '\\' && pos+1 < len(src) {
			if src[pos+1] != '/' {
				b.WriteByte('\\')
			}
			pos++
		}
		b.WriteByte(src[pos])
		if lim.MaxRegexBytes > 0 && b.Len() > lim.MaxRegexBytes {
			return nil, pos, tools.CommandLimitExceeded("readtags_expr_regex_bytes", int64(lim.MaxRegexBytes), int64(b.Len()))
		}
	}
	return nil, len(src), &rtExprParseError{Offset: start, Detail: "unterminated pattern"}
}

func scanRTAtom(src string, start int, lim readtagsExprLimits) (*rtExpr, int, error) {
	pos := start
	n := len(src)
	for pos < n && !isRTDelimiter(src[pos]) {
		pos++
		if lim.MaxTokenBytes > 0 && pos-start > lim.MaxTokenBytes {
			return nil, pos, tools.CommandLimitExceeded("readtags_expr_token_bytes", int64(lim.MaxTokenBytes), int64(pos-start))
		}
	}
	raw := src[start:pos]
	if raw == "#t" || raw == "#f" {
		return &rtExpr{Kind: rtExprBool, Start: start, Bool: raw == "#t"}, pos, nil
	}
	if digits := strings.TrimLeft(raw, "+-"); digits != "" && digits[0] >= '0' && digits[0] <= '9' {
		if v, err := strconv.ParseInt(raw, 10, 64); err == nil {
			return &rtExpr{Kind: rtExprInt, Start: start, Int: v}, pos, nil
		}
		if _, err := strconv.ParseFloat(raw, 64); err == nil {
			return nil, pos, &rtExprParseError{Offset: start, Detail: "not a whole number in range: " + raw}
		}
	}
	return &rtExpr{Kind: rtExprSymbol, Start: start, Str: raw}, pos, nil
}

func isRTDelimiter(c byte) bool {
	switch c {
	case ' ', '\t', '\r', '\n', '\f', '\v', '(', ')', '"', ';':
		return true
	default:
		return false
	}
}

func formatRTExpr(e *rtExpr) string {
	switch e.Kind {
	case rtExprSymbol:
		return e.Str
	case rtExprString:
		return spellRTString(e.Str)
	case rtExprInt:
		return strconv.FormatInt(e.Int, 10)
	case rtExprBool:
		return spellRTBool(e.Bool)
	case rtExprRegex:
		return spellRTRegex(e.Str, e.RegexFold)
	default:
		parts := make([]string, len(e.List))
		for i, item := range e.List {
			parts[i] = formatRTExpr(item)
		}
		return "(" + strings.Join(parts, " ") + ")"
	}
}

func spellRTBool(value bool) string {
	if value {
		return "#t"
	}
	return "#f"
}

var rtStringEscapes = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\t", `\t`, "\r", `\r`, "\f", `\f`)

func spellRTString(text string) string { return `"` + rtStringEscapes.Replace(text) + `"` }

func spellRTRegex(pattern string, fold bool) string {
	text := "#/" + strings.ReplaceAll(pattern, "/", `\/`) + "/"
	if fold {
		text += "i"
	}
	return text
}
