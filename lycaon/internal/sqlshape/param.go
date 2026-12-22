package sqlshape

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// ParamType identifies the SQLite storage class of a bound --param literal.
type ParamType string

const (
	ParamNull    ParamType = "null"
	ParamInteger ParamType = "integer"
	ParamReal    ParamType = "real"
	ParamText    ParamType = "text"
	ParamBlob    ParamType = "blob"
)

// ParamValue preserves the exact SQL type and value of a --param literal across
// admission, duplicate detection, persistence, and host command rendering.
type ParamValue struct {
	Type    ParamType `json:"type"`
	Int64   int64     `json:"int64,omitempty"`
	Float64 float64   `json:"float64,omitempty"`
	Text    string    `json:"text,omitempty"`
	Blob    []byte    `json:"blob,omitempty"`
}

// NullParam returns a SQL NULL parameter value.
func NullParam() ParamValue { return ParamValue{Type: ParamNull} }

// IntParam returns a SQL INTEGER parameter value.
func IntParam(v int64) ParamValue { return ParamValue{Type: ParamInteger, Int64: v} }

// RealParam returns a SQL REAL parameter value (normalizing -0 to +0 and NaN
// to canonical quiet NaN).
func RealParam(v float64) ParamValue {
	if math.IsNaN(v) {
		v = math.NaN()
	} else if v == 0 {
		v = 0
	}
	return ParamValue{Type: ParamReal, Float64: v}
}

type paramValueJSON struct {
	Type      ParamType `json:"type"`
	Int64     int64     `json:"int64,omitempty"`
	Float64   float64   `json:"float64,omitempty"`
	NonFinite string    `json:"non_finite,omitempty"`
	Text      string    `json:"text,omitempty"`
	Blob      []byte    `json:"blob,omitempty"`
}

// MarshalJSON encodes ParamValue explicitly handling nonfinite IEEE 754 reals
// (NaN, +Inf, -Inf) so persistence and envelopes never fail on nonfinite values.
func (p ParamValue) MarshalJSON() ([]byte, error) {
	wire := paramValueJSON{
		Type:  p.Type,
		Int64: p.Int64,
		Text:  p.Text,
		Blob:  p.Blob,
	}
	if p.Type == ParamReal {
		switch {
		case math.IsNaN(p.Float64):
			wire.NonFinite = "NaN"
		case math.IsInf(p.Float64, 1):
			wire.NonFinite = "+Inf"
		case math.IsInf(p.Float64, -1):
			wire.NonFinite = "-Inf"
		default:
			wire.Float64 = p.Float64
		}
	}
	return json.Marshal(wire)
}

// UnmarshalJSON decodes ParamValue including explicit nonfinite markers.
func (p *ParamValue) UnmarshalJSON(data []byte) error {
	var wire paramValueJSON
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	p.Type = wire.Type
	p.Int64 = wire.Int64
	p.Float64 = wire.Float64
	p.Text = wire.Text
	p.Blob = wire.Blob
	if p.Type == ParamReal && wire.NonFinite != "" {
		switch wire.NonFinite {
		case "NaN":
			p.Float64 = math.NaN()
		case "+Inf":
			p.Float64 = math.Inf(1)
		case "-Inf":
			p.Float64 = math.Inf(-1)
		default:
			return fmt.Errorf("unknown non_finite marker %q", wire.NonFinite)
		}
	}
	return nil
}

// TextParam returns a SQL TEXT parameter value.
func TextParam(v string) ParamValue { return ParamValue{Type: ParamText, Text: v} }

// BlobParam returns a SQL BLOB parameter value.
func BlobParam(v []byte) ParamValue {
	cp := make([]byte, len(v))
	copy(cp, v)
	return ParamValue{Type: ParamBlob, Blob: cp}
}

// Any returns the Go/database-driver value for SQLite parameter binding.
func (p ParamValue) Any() any {
	switch p.Type {
	case ParamNull:
		return nil
	case ParamInteger:
		return p.Int64
	case ParamReal:
		return p.Float64
	case ParamText:
		return p.Text
	case ParamBlob:
		cp := make([]byte, len(p.Blob))
		copy(cp, p.Blob)
		return cp
	default:
		return nil
	}
}

// Equal reports typed equality (e.g., integer 1 != text '1').
func (p ParamValue) Equal(other ParamValue) bool {
	if p.Type != other.Type {
		return false
	}
	switch p.Type {
	case ParamNull:
		return true
	case ParamInteger:
		return p.Int64 == other.Int64
	case ParamReal:
		if math.IsNaN(p.Float64) && math.IsNaN(other.Float64) {
			return true
		}
		return math.Float64bits(p.Float64) == math.Float64bits(other.Float64)
	case ParamText:
		return p.Text == other.Text
	case ParamBlob:
		if len(p.Blob) != len(other.Blob) {
			return false
		}
		for i := range p.Blob {
			if p.Blob[i] != other.Blob[i] {
				return false
			}
		}
		return true
	default:
		return false
	}
}

// ParseSQLLiteral parses one --param SQL literal: NULL, integer, real,
// single-quoted string ('...'), or hex blob (X'...' / x'...').
// Unquoted words that are not valid SQL literals are rejected.
func ParseSQLLiteral(raw string) (ParamValue, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ParamValue{}, fmt.Errorf("empty SQL literal")
	}
	if strings.EqualFold(s, "NULL") {
		return NullParam(), nil
	}
	// Single-quoted string literal
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		return parseSQLStringLiteral(s)
	}
	// Hex blob literal: X'...' or x'...'
	if len(s) >= 3 && (s[0] == 'X' || s[0] == 'x') && s[1] == '\'' && s[len(s)-1] == '\'' {
		inner := s[2 : len(s)-1]
		if len(inner)%2 != 0 {
			return ParamValue{}, fmt.Errorf("odd-length hex blob literal")
		}
		b, err := hex.DecodeString(inner)
		if err != nil {
			return ParamValue{}, fmt.Errorf("invalid hex blob literal: %w", err)
		}
		return BlobParam(b), nil
	}
	// Numeric literal (optional leading + or -)
	return parseSQLNumberLiteral(s)
}

func parseSQLStringLiteral(s string) (ParamValue, error) {
	var b strings.Builder
	i := 1
	end := len(s) - 1
	for i < end {
		if s[i] == '\'' {
			if i+1 < end && s[i+1] == '\'' {
				b.WriteByte('\'')
				i += 2
				continue
			}
			return ParamValue{}, fmt.Errorf("unescaped quote inside SQL string literal")
		}
		b.WriteByte(s[i])
		i++
	}
	return TextParam(b.String()), nil
}

func parseSQLNumberLiteral(s string) (ParamValue, error) {
	num := s
	if num[0] == '+' || num[0] == '-' {
		num = num[1:]
	}
	if num == "" {
		return ParamValue{}, fmt.Errorf("invalid SQL literal %q", s)
	}
	hasDot := strings.ContainsRune(num, '.')
	hasExp := strings.ContainsAny(num, "eE")
	if !hasDot && !hasExp {
		// Must be strictly ASCII digits after optional sign.
		for i := 0; i < len(num); i++ {
			if num[i] < '0' || num[i] > '9' {
				return ParamValue{}, fmt.Errorf("unquoted non-literal %q; wrap text values in single quotes", s)
			}
		}
		v, err := strconv.ParseInt(s, 10, 64)
		if err == nil {
			return IntParam(v), nil
		}
		// Overflowing integer falls back to REAL like SQLite.
		f, fErr := strconv.ParseFloat(s, 64)
		if fErr != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return ParamValue{}, fmt.Errorf("numeric literal out of range: %q", s)
		}
		return RealParam(f), nil
	}
	// Validate real literal syntax (no hex, underscores, NaN, Inf).
	if !isSQLRealSyntax(num) {
		return ParamValue{}, fmt.Errorf("unquoted non-literal %q; wrap text values in single quotes", s)
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return ParamValue{}, fmt.Errorf("invalid numeric literal %q", s)
	}
	return RealParam(f), nil
}

func isSQLRealSyntax(s string) bool {
	i := 0
	digitsBefore := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		digitsBefore++
		i++
	}
	digitsAfter := 0
	if i < len(s) && s[i] == '.' {
		i++
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			digitsAfter++
			i++
		}
	}
	if digitsBefore == 0 && digitsAfter == 0 {
		return false
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			i++
		}
		expDigits := 0
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			expDigits++
			i++
		}
		if expDigits == 0 {
			return false
		}
	}
	return i == len(s)
}

// FormatSQLLiteral renders p as a canonical SQL literal that round-trips
// through ParseSQLLiteral with identical type and value.
func FormatSQLLiteral(p ParamValue) string {
	switch p.Type {
	case ParamNull:
		return "NULL"
	case ParamInteger:
		return strconv.FormatInt(p.Int64, 10)
	case ParamReal:
		if math.IsNaN(p.Float64) {
			return "NULL"
		}
		if math.IsInf(p.Float64, 1) {
			return "9e999"
		}
		if math.IsInf(p.Float64, -1) {
			return "-9e999"
		}
		s := strconv.FormatFloat(p.Float64, 'g', -1, 64)
		if !strings.ContainsAny(s, ".eE") {
			s += ".0"
		}
		return s
	case ParamText:
		return "'" + strings.ReplaceAll(p.Text, "'", "''") + "'"
	case ParamBlob:
		return "X'" + strings.ToUpper(hex.EncodeToString(p.Blob)) + "'"
	default:
		return "NULL"
	}
}

// FormatParamFlag renders a --param value for shell command display: SQL
// quoting first, then POSIX shell single-quoting when needed.
func FormatParamFlag(p ParamValue) string {
	sqlLit := FormatSQLLiteral(p)
	if p.Type == ParamInteger || p.Type == ParamReal || p.Type == ParamNull {
		return sqlLit
	}
	return ShellQuote(sqlLit)
}

// ShellQuote wraps s in safe POSIX shell single quotes, escaping embedded
// single quotes as '\'' so every character survives shell parsing verbatim.
func ShellQuote(s string) string {
	if s == "" {
		return "''"
	}
	if !strings.ContainsAny(s, " \t\n\r'\"\\$`!&|;<>()*?[]{}#~") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
