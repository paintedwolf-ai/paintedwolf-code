package tsparse

// TextKind is how the text of a syntax node takes part in a program.
type TextKind uint8

const (
	// TextCode is executable text. It is also every node kind not listed
	// below, so an unlisted kind is never hidden as comment or literal.
	TextCode TextKind = iota
	// TextComment is a comment; nothing inside it executes.
	TextComment
	// TextLiteral is a string or character literal.
	TextLiteral
	// TextInterpolation is code embedded inside a literal.
	TextInterpolation
)

// nodeTextKinds is the one table of exact node kinds, across the bundled
// grammars, whose text is a comment or literal, or code inside a literal.
var nodeTextKinds = map[string]TextKind{
	"comment":       TextComment,
	"line_comment":  TextComment,
	"block_comment": TextComment,
	"pod":           TextComment,

	"string":                         TextLiteral,
	"string_literal":                 TextLiteral,
	"raw_string_literal":             TextLiteral,
	"interpreted_string_literal":     TextLiteral,
	"verbatim_string_characters":     TextLiteral,
	"expandable_string_literal":      TextLiteral,
	"expandable_here_string_literal": TextLiteral,
	"single_quoted_string":           TextLiteral,
	"double_quoted_string":           TextLiteral,
	"template_string":                TextLiteral,
	"char_literal":                   TextLiteral,
	"character_literal":              TextLiteral,
	"rune_literal":                   TextLiteral,

	"interpolation":           TextInterpolation,
	"interpolated_expression": TextInterpolation,
	"sub_expression":          TextInterpolation,
	"string_interpolation":    TextInterpolation,
	"template_substitution":   TextInterpolation,
}

// NodeTextKind classifies a node by its exact kind.
func NodeTextKind(nodeType string) TextKind {
	return nodeTextKinds[nodeType]
}
