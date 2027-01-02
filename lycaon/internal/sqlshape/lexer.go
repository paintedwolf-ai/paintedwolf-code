package sqlshape

import (
	"fmt"
	"strconv"
	"strings"
)

// TokenKind classifies a SQLite lexical token.
type TokenKind int

const (
	TokEOF TokenKind = iota
	TokIdent
	TokQuotedIdent
	TokString
	TokBlob
	TokInt
	TokReal
	TokParam
	TokOp
	TokPunct
)

// Token is one SQLite lexical token with byte offsets into the source SQL.
type Token struct {
	Kind  TokenKind
	Raw   string
	Value string // unquoted text for ident/string/blob
	Upper string // uppercase keyword/ident for matching
	Pos   int
	End   int
	Param int // the number that SQLite gives a placeholder, from 1
}

// Lex tokenizes a SQLite statement, stripping comments and whitespace.
func Lex(sql string) ([]Token, error) {
	var tokens []Token
	params := 0
	n := len(sql)
	i := 0
	for i < n {
		c := sql[i]
		// Whitespace
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' {
			i++
			continue
		}
		// Line comment --
		if c == '-' && i+1 < n && sql[i+1] == '-' {
			i += 2
			for i < n && sql[i] != '\n' {
				i++
			}
			continue
		}
		// Block comment /* ... */
		if c == '/' && i+1 < n && sql[i+1] == '*' {
			i += 2
			closed := false
			for i+1 < n {
				if sql[i] == '*' && sql[i+1] == '/' {
					i += 2
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, fmt.Errorf("unterminated block comment at offset %d", i)
			}
			continue
		}
		start := i
		// Blob literal X'...' or x'...'
		if (c == 'X' || c == 'x') && i+1 < n && sql[i+1] == '\'' {
			i += 2
			for i < n && sql[i] != '\'' {
				i++
			}
			if i >= n {
				return nil, fmt.Errorf("unterminated blob literal at offset %d", start)
			}
			i++
			raw := sql[start:i]
			tokens = append(tokens, Token{Kind: TokBlob, Raw: raw, Value: raw[2 : len(raw)-1], Pos: start, End: i})
			continue
		}
		// String literal '...'
		if c == '\'' {
			tok, next, err := lexQuoted(sql, i, '\'', TokString)
			if err != nil {
				return nil, err
			}
			tokens = append(tokens, tok)
			i = next
			continue
		}
		// Double-quoted or backtick-quoted identifier
		if c == '"' || c == '`' {
			tok, next, err := lexQuoted(sql, i, c, TokQuotedIdent)
			if err != nil {
				return nil, err
			}
			tok.Upper = strings.ToUpper(tok.Value)
			tokens = append(tokens, tok)
			i = next
			continue
		}
		// Bracket-quoted identifier [...]
		if c == '[' {
			i++
			for i < n && sql[i] != ']' {
				i++
			}
			if i >= n {
				return nil, fmt.Errorf("unterminated bracket identifier at offset %d", start)
			}
			val := sql[start+1 : i]
			i++
			tokens = append(tokens, Token{Kind: TokQuotedIdent, Raw: sql[start:i], Value: val, Upper: strings.ToUpper(val), Pos: start, End: i})
			continue
		}
		// Parameter placeholder ? or ?NNN
		if c == '?' {
			i++
			for i < n && sql[i] >= '0' && sql[i] <= '9' {
				i++
			}
			raw := sql[start:i]
			// A bare ? is one more than the largest number before it.
			number := params + 1
			if len(raw) > 1 {
				var err error
				if number, err = strconv.Atoi(raw[1:]); err != nil || number < 1 {
					return nil, fmt.Errorf("invalid parameter %s at offset %d", raw, start)
				}
			}
			params = max(params, number)
			tokens = append(tokens, Token{Kind: TokParam, Raw: raw, Value: raw, Pos: start, End: i, Param: number})
			continue
		}
		// Number literal
		if (c >= '0' && c <= '9') || (c == '.' && i+1 < n && sql[i+1] >= '0' && sql[i+1] <= '9') {
			tok, next := lexNumber(sql, i)
			tokens = append(tokens, tok)
			i = next
			continue
		}
		// Identifier or keyword
		if isIdentStart(c) {
			i++
			for i < n && isIdentCont(sql[i]) {
				i++
			}
			raw := sql[start:i]
			tokens = append(tokens, Token{Kind: TokIdent, Raw: raw, Value: raw, Upper: strings.ToUpper(raw), Pos: start, End: i})
			continue
		}
		// Multi-char operators
		if i+1 < n {
			two := sql[i : i+2]
			switch two {
			case "<=", ">=", "<>", "!=", "||", "==", "<<", ">>":
				i += 2
				tokens = append(tokens, Token{Kind: TokOp, Raw: two, Value: two, Upper: two, Pos: start, End: i})
				continue
			}
		}
		// Single-char operators and punctuation
		switch c {
		case '=', '<', '>', '+', '-', '*', '/', '%', '&', '|', '~':
			i++
			s := sql[start:i]
			tokens = append(tokens, Token{Kind: TokOp, Raw: s, Value: s, Upper: s, Pos: start, End: i})
		case '(', ')', ',', '.', ';':
			i++
			s := sql[start:i]
			tokens = append(tokens, Token{Kind: TokPunct, Raw: s, Value: s, Upper: s, Pos: start, End: i})
		default:
			return nil, fmt.Errorf("unexpected character %q at offset %d", c, i)
		}
	}
	tokens = append(tokens, Token{Kind: TokEOF, Pos: n, End: n})
	return tokens, nil
}

func lexQuoted(sql string, start int, quote byte, kind TokenKind) (Token, int, error) {
	n := len(sql)
	i := start + 1
	var b strings.Builder
	for i < n {
		if sql[i] == quote {
			if i+1 < n && sql[i+1] == quote {
				b.WriteByte(quote)
				i += 2
				continue
			}
			i++
			return Token{Kind: kind, Raw: sql[start:i], Value: b.String(), Pos: start, End: i}, i, nil
		}
		b.WriteByte(sql[i])
		i++
	}
	return Token{}, start, fmt.Errorf("unterminated quoted token at offset %d", start)
}

func lexNumber(sql string, start int) (Token, int) {
	n := len(sql)
	i := start
	isReal := false
	for i < n && sql[i] >= '0' && sql[i] <= '9' {
		i++
	}
	if i < n && sql[i] == '.' {
		isReal = true
		i++
		for i < n && sql[i] >= '0' && sql[i] <= '9' {
			i++
		}
	}
	if i < n && (sql[i] == 'e' || sql[i] == 'E') {
		isReal = true
		i++
		if i < n && (sql[i] == '+' || sql[i] == '-') {
			i++
		}
		for i < n && sql[i] >= '0' && sql[i] <= '9' {
			i++
		}
	}
	raw := sql[start:i]
	kind := TokInt
	if isReal {
		kind = TokReal
	}
	return Token{Kind: kind, Raw: raw, Value: raw, Upper: raw, Pos: start, End: i}, i
}

func isIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || c >= 0x80
}

func isIdentCont(c byte) bool {
	return isIdentStart(c) || (c >= '0' && c <= '9') || c == '$'
}

// CountParamPlaceholders returns how many values the placeholders in tokens take.
func CountParamPlaceholders(tokens []Token) int {
	count := 0
	for _, tok := range tokens {
		if tok.Kind == TokParam {
			count = max(count, tok.Param)
		}
	}
	return count
}

// NormalizeSQL produces a whitespace-normalized canonical representation of
// tokens for duplicate detection and statement hashing.
func NormalizeSQL(tokens []Token) string {
	var b strings.Builder
	for i, tok := range tokens {
		if tok.Kind == TokEOF {
			break
		}
		if tok.Kind == TokPunct && tok.Raw == ";" {
			continue
		}
		if i > 0 {
			prev := tokens[i-1]
			needSpace := true
			if prev.Raw == "(" || prev.Raw == "." || tok.Raw == ")" || tok.Raw == "," || tok.Raw == "." {
				needSpace = false
			}
			if prev.Kind == TokIdent && tok.Raw == "(" {
				needSpace = false
			}
			if needSpace {
				b.WriteByte(' ')
			}
		}
		if tok.Kind == TokIdent {
			b.WriteString(strings.ToLower(tok.Raw))
		} else {
			b.WriteString(tok.Raw)
		}
	}
	return b.String()
}
