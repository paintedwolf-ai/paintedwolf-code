package storedrecords

import (
	"slices"
	"strings"
)

// hole stands in a statement's text for a part known only at run time.
const hole = '\x00'

type tokenKind byte

const (
	tokenWord tokenKind = iota
	tokenQuoted
	tokenLiteral
	tokenParameter
	tokenHole
	tokenSymbol
)

// lexeme is one lexical unit of SQL. Words are folded to lower case.
type lexeme struct {
	kind tokenKind
	text string
}

func (t lexeme) is(text string) bool { return t.kind == tokenSymbol && t.text == text }
func (t lexeme) isWord(words ...string) bool {
	return t.kind == tokenWord && slices.Contains(words, t.text)
}
func (t lexeme) isName() bool { return t.kind == tokenWord || t.kind == tokenQuoted }

type tokens []lexeme

func lex(sql string) tokens {
	var out tokens
	for i := 0; i < len(sql); {
		c := sql[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c == hole:
			out = append(out, lexeme{kind: tokenHole})
			i++
		case strings.HasPrefix(sql[i:], "--"):
			i = endOf(sql, i, "\n")
		case strings.HasPrefix(sql[i:], "/*"):
			i = endOf(sql, i+2, "*/")
		case c == '\'':
			end := quotedEnd(sql, i, '\'')
			out = append(out, lexeme{kind: tokenLiteral, text: sql[i:end]})
			i = end
		case c == '"' || c == '`' || c == '[':
			closing := c
			if c == '[' {
				closing = ']'
			}
			end := quotedEnd(sql, i, closing)
			name := strings.ToLower(strings.Trim(sql[i:end], "\"`[]"))
			if strings.ContainsRune(name, hole) {
				out = append(out, lexeme{kind: tokenHole})
			} else {
				out = append(out, lexeme{kind: tokenQuoted, text: name})
			}
			i = end
		case c == '?' || c == '@' || c == ':' || c == '$':
			end := i + 1
			for end < len(sql) && wordByte(sql[end]) {
				end++
			}
			out = append(out, lexeme{kind: tokenParameter, text: strings.TrimLeft(sql[i:end], "?@:$")})
			i = end
		case c >= '0' && c <= '9':
			end := i + 1
			for end < len(sql) && (wordByte(sql[end]) || sql[end] == '.') {
				end++
			}
			out = append(out, lexeme{kind: tokenLiteral, text: sql[i:end]})
			i = end
		case wordByte(c):
			end := i + 1
			for end < len(sql) && wordByte(sql[end]) {
				end++
			}
			out = append(out, lexeme{kind: tokenWord, text: strings.ToLower(sql[i:end])})
			i = end
		default:
			end := i + 1
			if strings.HasPrefix(sql[i:], "->>") {
				end += 2
			} else if end < len(sql) && slices.Contains([]string{"<=", ">=", "<>", "!=", "==", "||", "->", "<<", ">>"}, sql[i:end+1]) {
				end++
			}
			out = append(out, lexeme{kind: tokenSymbol, text: sql[i:end]})
			i = end
		}
	}
	return out.withNamedArguments()
}

func wordByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func endOf(sql string, from int, mark string) int {
	if at := strings.Index(sql[from:], mark); at >= 0 {
		return from + at + len(mark)
	}
	return len(sql)
}

func quotedEnd(sql string, start int, closing byte) int {
	for i := start + 1; i < len(sql); i++ {
		if sql[i] != closing {
			continue
		}
		if i+1 < len(sql) && sql[i+1] == closing {
			i++
			continue
		}
		return i + 1
	}
	return len(sql)
}

// withNamedArguments folds sqlc.arg(name) and sqlc.narg(name) to one parameter.
func (ts tokens) withNamedArguments() tokens {
	var out tokens
	for i := 0; i < len(ts); i++ {
		if i+5 < len(ts) && ts[i].isWord("sqlc") && ts[i+1].is(".") && ts[i+2].isWord("arg", "narg") && ts[i+3].is("(") {
			out = append(out, lexeme{kind: tokenParameter, text: strings.Trim(ts[i+4].text, "'")})
			i += 5
			continue
		}
		out = append(out, ts[i])
	}
	return out
}

// next is the first of words at or after from outside parentheses, or the end.
func (ts tokens) next(from int, words ...string) int {
	depth := 0
	for i := from; i < len(ts); i++ {
		switch {
		case ts[i].is("("):
			depth++
		case ts[i].is(")"):
			depth--
		case depth == 0 && ts[i].isWord(words...):
			return i
		}
	}
	return len(ts)
}

// closing is the index of the parenthesis that ends the group opened at open.
func (ts tokens) closing(open int) int {
	depth := 0
	for i := open; i < len(ts); i++ {
		if ts[i].is("(") {
			depth++
		} else if ts[i].is(")") {
			if depth--; depth == 0 {
				return i
			}
		}
	}
	return len(ts)
}

// split cuts at a symbol outside parentheses.
func (ts tokens) split(symbol string) []tokens {
	var out []tokens
	depth, start := 0, 0
	for i, t := range ts {
		switch {
		case t.is("("):
			depth++
		case t.is(")"):
			depth--
		case depth == 0 && t.is(symbol):
			out = append(out, ts[start:i])
			start = i + 1
		}
	}
	return append(out, ts[start:])
}

// name reads a possibly schema-qualified name and the index after it. The name
// is empty where the text is known only at run time.
func (ts tokens) name(at int) (string, int) {
	if at >= len(ts) || !ts[at].isName() {
		return "", min(at+1, len(ts))
	}
	if at+2 < len(ts) && ts[at+1].is(".") {
		return ts.name(at + 2)
	}
	return ts[at].text, at + 1
}

func (ts tokens) hasHole() bool {
	return slices.ContainsFunc(ts, func(t lexeme) bool { return t.kind == tokenHole })
}
