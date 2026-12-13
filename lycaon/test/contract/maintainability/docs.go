package maintainability

import "strings"

// docsCategory names the word budget a page under docs/ answers to.
func docsCategory(relative string) string {
	if strings.HasPrefix(relative, "docs/operations/") {
		return "operations_docs"
	}
	return "concept_docs"
}

// proseWords counts whitespace-separated words outside fenced code blocks.
func proseWords(body []byte) int {
	words, fence := 0, ""
	for _, line := range strings.Split(string(body), "\n") {
		trimmed := strings.TrimSpace(line)
		if fence != "" {
			// A fence closes on a run of its own character at least as long.
			if strings.HasPrefix(trimmed, fence) && strings.Trim(trimmed, fence[:1]) == "" {
				fence = ""
			}
			continue
		}
		if fence = fenceOpening(trimmed); fence == "" {
			words += len(strings.Fields(line))
		}
	}
	return words
}

// fenceOpening returns the run of three or more backticks or tildes that
// opens a fenced block, or "".
func fenceOpening(line string) string {
	for _, char := range []string{"`", "~"} {
		if run := len(line) - len(strings.TrimLeft(line, char)); run >= 3 {
			return line[:run]
		}
	}
	return ""
}
