package citationmd

// InOuterLiteralZone reports whether the byte range [start, end) overlaps any
// literal zone in source's outer Markdown structure without unwrapping a
// whole-response Markdown fence. Control lines must not be recognized inside
// fenced code blocks, indented code blocks, inline code spans, or raw HTML.
func InOuterLiteralZone(source string, start, end int) bool {
	if start < 0 || end <= start || end > len(source) {
		return false
	}
	outer := parseStructure(source)
	if outer.exhausted {
		return true
	}
	for _, z := range outer.zones {
		if z.Span.Start < end && start < z.Span.End {
			return true
		}
	}
	return false
}
