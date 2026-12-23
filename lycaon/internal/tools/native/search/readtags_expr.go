package search

import (
	"fmt"
	"strconv"
	"strings"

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
	End       int
	Str       string
	Int       int64
	Bool      bool
	RegexFold bool
	List      []*rtExpr
}

// readtagsExprLimits bounds S-expression parsing and evaluation before growth.
type readtagsExprLimits struct {
	MaxInputBytes  int
	MaxDepth       int
	MaxNodes       int
	MaxTokenBytes  int
	MaxStringBytes int
	MaxRegexBytes  int
	MaxEvalSteps   int64
}

func defaultReadtagsExprLimits() readtagsExprLimits {
	return readtagsExprLimits{
		MaxInputBytes:  32 << 10,
		MaxDepth:       64,
		MaxNodes:       2048,
		MaxTokenBytes:  4096,
		MaxStringBytes: 4096,
		MaxRegexBytes:  4096,
		MaxEvalSteps:   250_000,
	}
}

type rtExprParseError struct {
	Offset int
	Detail string
}

func (e *rtExprParseError) Error() string {
	return fmt.Sprintf("expression syntax error at byte %d: %s", e.Offset, e.Detail)
}

type rtListFrame struct {
	start int
	items []*rtExpr
}

// parseReadtagsExpr parses one S-expression using an explicit list stack and
// enforces all token, string, regex, node, nesting, and ProgramMemory caps before growth.
func parseReadtagsExpr(src string, lim readtagsExprLimits, ledger *rtMemoryLedger) (*rtExpr, error) {
	if lim.MaxInputBytes > 0 && len(src) > lim.MaxInputBytes {
		return nil, tools.CommandLimitExceeded("readtags_expr_input_bytes", int64(lim.MaxInputBytes), int64(len(src)))
	}
	if ledger != nil && len(src) > 0 {
		if err := ledger.reserveHeld(int64(len(src))); err != nil {
			return nil, err
		}
	}

	var (
		stack []*rtListFrame
		root  *rtExpr
		nodes int
		pos   = 0
		n     = len(src)
	)

	addNode := func(node *rtExpr) error {
		nodes++
		if lim.MaxNodes > 0 && nodes > lim.MaxNodes {
			return tools.CommandLimitExceeded("readtags_expr_nodes", int64(lim.MaxNodes), int64(nodes))
		}
		if ledger != nil {
			if err := ledger.reserveHeld(64 + int64(len(node.Str))); err != nil {
				return err
			}
		}
		if len(stack) > 0 {
			top := stack[len(stack)-1]
			top.items = append(top.items, node)
			return nil
		}
		if root != nil {
			return &rtExprParseError{Offset: node.Start, Detail: "unexpected trailing expression"}
		}
		root = node
		return nil
	}

	for pos < n {
		// Skip whitespace and ; line comments.
		for pos < n {
			c := src[pos]
			if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\f' || c == '\v' {
				pos++
				continue
			}
			if c == ';' {
				for pos < n && src[pos] != '\n' {
					pos++
				}
				continue
			}
			break
		}
		if pos >= n {
			break
		}

		c := src[pos]
		switch c {
		case '(':
			nextDepth := len(stack) + 1
			if lim.MaxDepth > 0 && nextDepth > lim.MaxDepth {
				return nil, tools.CommandLimitExceeded("readtags_expr_depth", int64(lim.MaxDepth), int64(nextDepth))
			}
			if root != nil && len(stack) == 0 {
				return nil, &rtExprParseError{Offset: pos, Detail: "unexpected trailing expression"}
			}
			stack = append(stack, &rtListFrame{start: pos})
			pos++

		case ')':
			if len(stack) == 0 {
				return nil, &rtExprParseError{Offset: pos, Detail: "unexpected closing parenthesis"}
			}
			frame := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			pos++
			node := &rtExpr{
				Kind:  rtExprList,
				Start: frame.start,
				End:   pos,
				List:  frame.items,
			}
			if err := addNode(node); err != nil {
				return nil, err
			}

		case '"':
			node, nextPos, err := scanRTString(src, pos, lim)
			if err != nil {
				return nil, err
			}
			pos = nextPos
			if err := addNode(node); err != nil {
				return nil, err
			}

		case '#':
			node, nextPos, err := scanRTHash(src, pos, lim)
			if err != nil {
				return nil, err
			}
			pos = nextPos
			if err := addNode(node); err != nil {
				return nil, err
			}

		default:
			node, nextPos, err := scanRTAtom(src, pos, lim)
			if err != nil {
				return nil, err
			}
			pos = nextPos
			if err := addNode(node); err != nil {
				return nil, err
			}
		}
	}

	if len(stack) > 0 {
		return nil, &rtExprParseError{Offset: stack[len(stack)-1].start, Detail: "unterminated list"}
	}
	if root == nil {
		return nil, &rtExprParseError{Offset: 0, Detail: "empty expression"}
	}
	return root, nil
}

func scanRTString(src string, start int, lim readtagsExprLimits) (*rtExpr, int, error) {
	pos := start + 1
	n := len(src)
	var b strings.Builder
	for pos < n {
		c := src[pos]
		if c == '"' {
			pos++
			return &rtExpr{Kind: rtExprString, Start: start, End: pos, Str: b.String()}, pos, nil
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
			case '\\':
				out = '\\'
			case '"':
				out = '"'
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

func scanRTHash(src string, start int, lim readtagsExprLimits) (*rtExpr, int, error) {
	if start+1 >= len(src) {
		return nil, start + 1, &rtExprParseError{Offset: start, Detail: "incomplete # token"}
	}
	switch src[start+1] {
	case 't', 'f':
		val := src[start+1] == 't'
		end := start + 2
		if end < len(src) && !isRTDelimiter(src[end]) {
			return nil, end, &rtExprParseError{Offset: start, Detail: "invalid boolean literal"}
		}
		return &rtExpr{Kind: rtExprBool, Start: start, End: end, Bool: val}, end, nil

	case '/':
		pos := start + 2
		n := len(src)
		var b strings.Builder
		for pos < n {
			c := src[pos]
			if c == '/' {
				pos++
				fold := false
				if pos < n && !isRTDelimiter(src[pos]) {
					if src[pos] == 'i' && (pos+1 >= n || isRTDelimiter(src[pos+1])) {
						fold = true
						pos++
					} else {
						return nil, pos, &rtExprParseError{Offset: pos, Detail: "invalid regex flag"}
					}
				}
				return &rtExpr{
					Kind:      rtExprRegex,
					Start:     start,
					End:       pos,
					Str:       b.String(),
					RegexFold: fold,
				}, pos, nil
			}
			if c == '\\' && pos+1 < n {
				next := src[pos+1]
				if next == '/' {
					if lim.MaxRegexBytes > 0 && b.Len()+1 > lim.MaxRegexBytes {
						return nil, pos, tools.CommandLimitExceeded("readtags_expr_regex_bytes", int64(lim.MaxRegexBytes), int64(b.Len()+1))
					}
					b.WriteByte('/')
					pos += 2
					continue
				}
				if lim.MaxRegexBytes > 0 && b.Len()+2 > lim.MaxRegexBytes {
					return nil, pos, tools.CommandLimitExceeded("readtags_expr_regex_bytes", int64(lim.MaxRegexBytes), int64(b.Len()+2))
				}
				b.WriteByte('\\')
				b.WriteByte(next)
				pos += 2
				continue
			}
			if lim.MaxRegexBytes > 0 && b.Len()+1 > lim.MaxRegexBytes {
				return nil, pos, tools.CommandLimitExceeded("readtags_expr_regex_bytes", int64(lim.MaxRegexBytes), int64(b.Len()+1))
			}
			b.WriteByte(c)
			pos++
		}
		return nil, pos, &rtExprParseError{Offset: start, Detail: "unterminated regex literal"}

	default:
		return nil, start + 1, &rtExprParseError{Offset: start, Detail: fmt.Sprintf("unsupported #%c literal", src[start+1])}
	}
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
	if isRTIntLiteral(raw) {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return nil, pos, &rtExprParseError{Offset: start, Detail: "integer overflow"}
		}
		return &rtExpr{Kind: rtExprInt, Start: start, End: pos, Int: v}, pos, nil
	}
	return &rtExpr{Kind: rtExprSymbol, Start: start, End: pos, Str: raw}, pos, nil
}

func isRTDelimiter(c byte) bool {
	switch c {
	case ' ', '\t', '\r', '\n', '\f', '\v', '(', ')', '"', ';':
		return true
	default:
		return false
	}
}

func isRTIntLiteral(s string) bool {
	if len(s) == 0 {
		return false
	}
	i := 0
	if s[0] == '-' || s[0] == '+' {
		if len(s) == 1 {
			return false
		}
		i = 1
	}
	for ; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func formatRTExpr(e *rtExpr) string {
	if e == nil {
		return "()"
	}
	switch e.Kind {
	case rtExprSymbol:
		return e.Str
	case rtExprString:
		return strconv.Quote(e.Str)
	case rtExprInt:
		return strconv.FormatInt(e.Int, 10)
	case rtExprBool:
		if e.Bool {
			return "#t"
		}
		return "#f"
	case rtExprRegex:
		if e.RegexFold {
			return "#/" + e.Str + "/i"
		}
		return "#/" + e.Str + "/"
	case rtExprList:
		parts := make([]string, len(e.List))
		for i, item := range e.List {
			parts[i] = formatRTExpr(item)
		}
		return "(" + strings.Join(parts, " ") + ")"
	default:
		return ""
	}
}
