package pongoplain

import (
	"fmt"
	"regexp"
	"strings"
)

var includeTag = regexp.MustCompile(`\{%-?\s*include\s+"([^"]+)"(?:\s+with\s+([^%]*?))?\s*-?%\}`)

// InlineIncludes puts the text that read returns in place of each include tag,
// so that an isolated template can carry shared text. An include that read does
// not know stays, and the isolated policy refuses it.
func InlineIncludes(text string, read func(ref string) (string, bool)) (string, error) {
	return inlineIncludes(text, read, 0)
}

func inlineIncludes(text string, read func(ref string) (string, bool), depth int) (string, error) {
	if !strings.Contains(text, "include") {
		return text, nil
	}
	if depth > MaxCompositionDepth {
		return "", fmt.Errorf("%w: include nesting limit exceeded", ErrComposition)
	}
	var out strings.Builder
	last := 0
	for _, at := range includeTag.FindAllStringSubmatchIndex(text, -1) {
		body, ok := read(text[at[2]:at[3]])
		if !ok {
			continue
		}
		body, err := inlineIncludes(body, read, depth+1)
		if err != nil {
			return "", err
		}
		if at[4] >= 0 {
			body = "{% with " + text[at[4]:at[5]] + " %}" + body + "{% endwith %}"
		}
		out.WriteString(text[last:at[0]])
		out.WriteString(body)
		last = at[1]
	}
	out.WriteString(text[last:])
	return out.String(), nil
}
