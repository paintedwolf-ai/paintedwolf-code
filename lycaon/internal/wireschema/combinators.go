package wireschema

// Combinators returns the JSON Schema keywords whose values are lists of
// subschemas, in tool projection precedence. Each caller gets its own copy.
func Combinators() []string {
	return []string{"oneOf", "anyOf", "allOf"}
}
