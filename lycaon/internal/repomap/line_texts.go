package repomap

import "strings"

// Bounds on the text carried with a tag.
const (
	signatureRunes = 160
	docRunes       = 240
	docLines       = 6
)

// lineTexts gives the text that goes with a definition. It works out each line
// once, however many definitions the line holds.
type lineTexts struct {
	lines            []string
	signatures, docs map[int]string
	// read counts the bytes of the lines that were looked at.
	read int
}

func newLineTexts(src []byte) *lineTexts {
	return &lineTexts{lines: strings.Split(string(src), "\n"), signatures: map[int]string{}, docs: map[int]string{}}
}

// at returns a line, counted from 1, without the space around it.
func (t *lineTexts) at(line int) string {
	if line < 1 || line > len(t.lines) {
		return ""
	}
	t.read += len(t.lines[line-1])
	return strings.TrimSpace(t.lines[line-1])
}

func (t *lineTexts) signature(line int) string {
	text, known := t.signatures[line]
	if !known {
		text = boundRunes(t.at(line), signatureRunes)
		t.signatures[line] = text
	}
	return text
}

var commentMarkers = []string{"///", "//!", "//", "/**", "/*", "*/", "*", "#", "--", "\"\"\""}

// doc joins the comment lines directly above a definition; a blank line ends
// it. Below an attribute the text is the one above the attribute.
func (t *lineTexts) doc(line int) string {
	var above []int
	text, known := t.docs[line]
	for !known {
		above = append(above, line)
		if up := t.at(line - 1); !strings.HasPrefix(up, "#[") && !strings.HasPrefix(up, "@") {
			text = t.comment(line - 1)
			break
		}
		line--
		text, known = t.docs[line]
	}
	for _, line := range above {
		t.docs[line] = text
	}
	return text
}

// comment joins the comment lines that end at line. Attributes between them
// are passed over.
func (t *lineTexts) comment(line int) string {
	var parts []string
	for ; len(parts) < docLines; line-- {
		text := t.at(line)
		if strings.HasPrefix(text, "#[") || strings.HasPrefix(text, "@") {
			continue
		}
		marker := ""
		for _, m := range commentMarkers {
			if strings.HasPrefix(text, m) {
				marker = m
				break
			}
		}
		if marker == "" {
			break
		}
		parts = append([]string{strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(text, marker), "*/"))}, parts...)
	}
	return boundRunes(strings.Join(parts, " "), docRunes)
}

func boundRunes(text string, limit int) string {
	count := 0
	for at := range text {
		if count == limit {
			return text[:at]
		}
		count++
	}
	return text
}
