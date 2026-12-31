package docedit

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

var (
	tomlBareKey = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	tomlNumber  = regexp.MustCompile(`^(?:[+-]?(?:0|[1-9](?:_?[0-9])*)(?:\.[0-9](?:_?[0-9])*)?(?:[eE][+-]?[0-9](?:_?[0-9])*)?|0x[0-9A-Fa-f](?:_?[0-9A-Fa-f])*|0o[0-7](?:_?[0-7])*|0b[01](?:_?[01])*)$`)
	tomlTime    = regexp.MustCompile(`^(?:[0-9]{4}-[0-9]{2}-[0-9]{2}(?:[Tt ][0-9]{2}:[0-9]{2}(?::[0-9]{2}(?:\.[0-9]+)?)?(?:[Zz]|[+-][0-9]{2}:[0-9]{2})?)?|[0-9]{2}:[0-9]{2}(?::[0-9]{2}(?:\.[0-9]+)?)?)$`)
)

// tomlWriter writes new TOML keys, values and tables.
type tomlWriter struct {
	newline string
	quote   Quoter
}

func tomlKey(k string) string {
	if tomlBareKey.MatchString(k) {
		return k
	}
	return tomlString(k)
}

func tomlDotted(keys []string) string {
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = tomlKey(k)
	}
	return strings.Join(parts, ".")
}

func tomlString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	escapes := map[rune]string{'"': `\"`, '\\': `\\`, '\b': `\b`, '\t': `\t`, '\n': `\n`, '\f': `\f`, '\r': `\r`}
	for _, r := range s {
		if escaped, ok := escapes[r]; ok {
			b.WriteString(escaped)
		} else if r < 0x20 || r == 0x7f {
			fmt.Fprintf(&b, `\u%04X`, r)
		} else {
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func tomlNumberText(text string) (string, error) {
	switch canonical := CanonicalNumber(text); canonical {
	case "nan", "inf", "-inf":
		return canonical, nil
	}
	if !tomlNumber.MatchString(text) {
		plain, ok := DecimalText(text)
		if !ok || !tomlNumber.MatchString(plain) {
			return "", &Unrepresentable{Detail: "TOML has no spelling for " + text}
		}
		text = plain
	}
	if whole, ok := integerText(text); ok {
		if _, err := strconv.ParseInt(whole, 10, 64); err != nil {
			return "", &Unrepresentable{Detail: fmt.Sprintf("integer %s exceeds the TOML 64-bit range", whole)}
		}
	}
	return text, nil
}

func (w tomlWriter) scalar(v *Value) (string, error) {
	if v.Meta.Tag != "" || v.Meta.Anchor != "" {
		return "", &Unrepresentable{Detail: "TOML has no tags or anchors"}
	}
	switch v.Kind {
	case Bool:
		return strings.ToLower(v.Text), nil
	case Number:
		return tomlNumberText(v.Text)
	case String:
		return w.quote.spell(v.Text, tomlString(v.Text))
	case Time:
		if tomlTime.MatchString(v.Text) {
			return v.Text, nil
		}
		return w.quote.spell(v.Text, tomlString(v.Text))
	case Null:
		return "", &Unrepresentable{Detail: "TOML has no null value"}
	default:
		return "", &Unrepresentable{Detail: "TOML has no aliases"}
	}
}

func (w tomlWriter) inlineKey(m Member) (string, error) { return tomlKey(m.Key) + " = ", nil }

func (w tomlWriter) inline(v *Value, lead string, _ bool) (string, error) {
	if !v.collection() {
		return w.scalar(v)
	}
	parts := make([]string, v.size())
	for i := range parts {
		m := v.child(i)
		value, err := w.inline(m.Value, lead, false)
		if err != nil {
			return "", err
		}
		if v.Kind == Mapping {
			value = tomlKey(m.Key) + " = " + value
		}
		parts[i] = value
	}
	switch {
	case v.Kind == Sequence:
		return "[" + strings.Join(parts, ", ") + "]", nil
	case len(parts) == 0:
		return "{}", nil
	}
	return "{ " + strings.Join(parts, ", ") + " }", nil
}

// tables reports whether a value is written as an array of tables.
func tables(v *Value) bool {
	if v.Kind != Sequence || len(v.Items) == 0 {
		return false
	}
	for _, item := range v.Items {
		if item.Kind != Mapping {
			return false
		}
	}
	return true
}

// comments writes the comment lines above a statement.
func (w tomlWriter) above(m Meta) string {
	if m.Head == "" {
		return ""
	}
	return commentLines(m.Head, "", w.newline) + w.newline
}

// line writes one key with its value and comments.
func (w tomlWriter) line(key, lead string, v *Value) (string, error) {
	value, err := w.inline(v, "", false)
	head := w.above(v.Meta)
	if head != "" {
		head = lead + commentLines(v.Meta.Head, lead, w.newline) + w.newline
	}
	return head + lead + key + " = " + value + prefixed(" ", NormalComment(v.Meta.Line)) + w.newline, err
}

// section writes a table, or one table of an array, with those below it. Each
// table follows an empty line.
func (w tomlWriter) section(keys []string, v *Value, element bool) (string, error) {
	var plain, below strings.Builder
	for _, m := range v.Members {
		path := append(append([]string(nil), keys...), m.Key)
		var text string
		var err error
		switch {
		case m.Value.Kind == Mapping:
			text, err = w.section(path, m.Value, false)
			below.WriteString(text)
		case tables(m.Value):
			for _, item := range m.Value.Items {
				if text, err = w.section(path, item, true); err != nil {
					break
				}
				below.WriteString(text)
			}
		default:
			text, err = w.line(tomlKey(m.Key), "", m.Value)
			plain.WriteString(text)
		}
		if err != nil {
			return "", err
		}
	}
	open, closing := "[", "]"
	if element {
		open, closing = "[[", "]]"
	} else if plain.Len() == 0 && below.Len() > 0 && commentsOf(v) == (comments{}) {
		return below.String(), nil
	}
	return w.newline + w.above(v.Meta) + open + tomlDotted(keys) + closing + prefixed(" ", NormalComment(v.Meta.Line)) + w.newline + plain.String() + below.String(), nil
}
