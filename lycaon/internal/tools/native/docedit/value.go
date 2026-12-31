// Package docedit changes a JSON, YAML or TOML text where a program's result
// differs from what the program was given, and nowhere else.
//
// A document is a tree of places: byte ranges in the text, which holds no byte
// order mark; reading and writing the file keeps that. The program's input
// and result are Values made by one conversion. Walking both beside the places
// yields the new text; whatever is equal is copied from the source, never
// written again.
package docedit

import (
	"hash/fnv"
	"math/big"
	"strconv"
	"strings"
)

// Kind is what a value is, apart from how it is written.
type Kind uint8

const (
	Null Kind = iota
	Bool
	Number
	String
	// Time is a date or time the format writes without quotes.
	Time
	// Alias refers to the anchor its Text names.
	Alias
	Sequence
	Mapping
)

// Style is a requested YAML presentation. Zero leaves it to the writer.
type Style uint8

const (
	AnyStyle Style = iota
	DoubleQuoted
	SingleQuoted
	Literal
	Folded
	Flow
)

// Meta is what a node states beside its value.
type Meta struct {
	// Tag is an explicit tag; implied tags are left empty.
	Tag    string
	Anchor string
	Style  Style
	Head   string
	Line   string
	Foot   string
}

// Value is one node of a document or of a program's result. A number's Text is
// its literal, so 3.10 and 3.1 are different values.
type Value struct {
	Kind    Kind
	Text    string
	Items   []*Value
	Members []Member
	Meta    Meta
	// Origin identifies the source node this value came from; zero is unknown.
	Origin int
	// Stated marks a kind the edit chose itself, which the replaced text's
	// kind doesn't change.
	Stated bool
}

// Member is one entry of a mapping.
type Member struct {
	Key     string
	KeyKind Kind
	KeyMeta Meta
	Value   *Value
}

func (v *Value) collection() bool { return v.Kind == Sequence || v.Kind == Mapping }

func (v *Value) size() int { return len(v.Items) + len(v.Members) }

// child returns the i-th element or member as a member; elements have no key.
func (v *Value) child(i int) Member {
	if v.Kind == Mapping {
		return v.Members[i]
	}
	return Member{Value: v.Items[i]}
}

// Member returns the value at key.
func (v *Value) Member(key string) (*Value, bool) {
	for i := range v.Members {
		if v.Members[i].Key == key {
			return v.Members[i].Value, true
		}
	}
	return nil, false
}

// same reports whether nothing about the value was changed.
func same(a, b *Value) bool {
	if a.Kind != b.Kind || a.Text != b.Text || a.Meta != b.Meta || a.size() != b.size() {
		return false
	}
	for i := range a.size() {
		x, y := a.child(i), b.child(i)
		if x.Key != y.Key || x.KeyMeta != y.KeyMeta || !same(x.Value, y.Value) {
			return false
		}
	}
	return true
}

func fingerprint(v *Value) uint64 {
	h := fnv.New64a()
	var add func(*Value)
	add = func(v *Value) {
		_, _ = h.Write([]byte{byte(v.Kind), byte(v.Meta.Style)})
		for _, s := range []string{v.Text, v.Meta.Tag, v.Meta.Anchor, strconv.Itoa(v.size())} {
			_, _ = h.Write([]byte(s))
			_, _ = h.Write([]byte{0})
		}
		for i := range v.size() {
			m := v.child(i)
			_, _ = h.Write([]byte(m.Key))
			_, _ = h.Write([]byte{0})
			add(m.Value)
		}
	}
	add(v)
	return h.Sum64()
}

// agree reports whether a reader of the written text sees the wanted value.
// Numbers agree by value, since a reader may spell them its own way, and a
// date agrees with its text. It returns the path of the first difference.
func agree(want, got *Value, ordered bool) (path []int, ok bool) {
	if !agreeNode(want, got) || want.size() != got.size() {
		return nil, false
	}
	for i := range want.size() {
		x := want.child(i)
		y, found := counterpart(x, got, i, ordered)
		if !found {
			return []int{i}, false
		}
		if below, ok := agree(x.Value, y, ordered); !ok {
			return append([]int{i}, below...), false
		}
	}
	return nil, true
}

func counterpart(m Member, in *Value, i int, ordered bool) (*Value, bool) {
	if in.Kind == Mapping && !ordered {
		return in.Member(m.Key)
	}
	c := in.child(i)
	return c.Value, c.Key == m.Key
}

func agreeNode(a, b *Value) bool {
	if a.Meta.Anchor != b.Meta.Anchor || customTag(a.Meta.Tag) != customTag(b.Meta.Tag) {
		return false
	}
	text := func(k Kind) bool { return k == String || k == Time }
	if text(a.Kind) && text(b.Kind) {
		return a.Text == b.Text
	}
	if a.Kind != b.Kind {
		return false
	}
	switch a.Kind {
	case Number:
		return a.Text == b.Text || CanonicalNumber(a.Text) == CanonicalNumber(b.Text)
	case Bool:
		return strings.EqualFold(a.Text, b.Text)
	case Alias:
		return a.Text == b.Text
	default:
		return true
	}
}

// customTag drops the core tags, which a value's kind already states.
func customTag(tag string) string {
	switch tag {
	case "!!null", "!!bool", "!!int", "!!float", "!!str", "!!timestamp", "!!map", "!!seq", "!!merge":
		return ""
	}
	return tag
}

// CanonicalNumber is one spelling per numeric value. It never expands an
// exponent, so a short literal cannot cost more than its length.
func CanonicalNumber(text string) string {
	s := strings.ToLower(strings.ReplaceAll(text, "_", ""))
	sign := ""
	switch {
	case strings.HasPrefix(s, "-"):
		sign, s = "-", s[1:]
	case strings.HasPrefix(s, "+"):
		s = s[1:]
	}
	switch strings.TrimPrefix(s, ".") {
	case "nan":
		return "nan"
	case "inf":
		return sign + "inf"
	}
	if whole, ok := integerText(s); ok {
		s = whole
	}
	mantissa, exponentText, _ := strings.Cut(s, "e")
	exponent := new(big.Int)
	if exponentText != "" {
		if _, ok := exponent.SetString(exponentText, 10); !ok {
			return text
		}
	}
	whole, fraction, _ := strings.Cut(mantissa, ".")
	digits := strings.TrimLeft(whole+fraction, "0")
	trimmed := strings.TrimRight(digits, "0")
	if trimmed == "" {
		return "0"
	}
	exponent.Add(exponent, big.NewInt(int64(len(digits)-len(trimmed)-len(fraction))))
	return sign + trimmed + "e" + exponent.String()
}

// integerText is the decimal spelling of an integer literal in any base. Only
// YAML can state a leading zero, and there 0644 is octal, as a file mode is
// meant; digits that are not octal are decimal.
func integerText(text string) (string, bool) {
	s := strings.TrimPrefix(strings.ReplaceAll(text, "_", ""), "+")
	n, ok := new(big.Int).SetString(s, 0)
	if !ok {
		if n, ok = new(big.Int).SetString(s, 10); !ok {
			return "", false
		}
	}
	return n.String(), true
}

// DecimalText completes a decimal literal to digits on both sides of its
// point, without sign, separators or leading zeros other formats refuse.
func DecimalText(text string) (string, bool) {
	if whole, ok := integerText(text); ok {
		return whole, true
	}
	s := strings.TrimPrefix(strings.ReplaceAll(text, "_", ""), "+")
	sign := ""
	if strings.HasPrefix(s, "-") {
		sign, s = "-", s[1:]
	}
	at := strings.IndexAny(s, "eE")
	mantissa, exponent := s, ""
	if at >= 0 {
		mantissa, exponent = s[:at], s[at:]
	}
	whole, fraction, point := strings.Cut(mantissa, ".")
	if whole = strings.TrimLeft(whole, "0"); whole == "" {
		whole = "0"
	}
	if point && fraction == "" {
		fraction = "0"
	}
	if fraction != "" {
		whole += "." + fraction
	}
	return sign + whole + exponent, true
}
