package textfile

import (
	"bytes"
	"strings"
)

// SplitLines splits text into its lines, without their breaks. A line ends at a
// newline, and text after the last newline is a line too, so only an empty text
// has none.
func SplitLines(text string) []string {
	if text == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(text, "\n"), "\n")
}

// CountLines returns the number of lines SplitLines returns.
func CountLines[T string | []byte](text T) int {
	var counter LineCounter
	counter.Add([]byte(text))
	return int(counter.Lines())
}

// LineCounter counts the lines of a text that arrives in parts.
type LineCounter struct {
	breaks int64
	open   bool
}

// Add counts the next part.
func (c *LineCounter) Add(part []byte) {
	if len(part) == 0 {
		return
	}
	c.breaks += int64(bytes.Count(part, []byte{'\n'}))
	c.open = part[len(part)-1] != '\n'
}

// Lines returns the count over all parts so far.
func (c *LineCounter) Lines() int64 {
	if c.open {
		return c.breaks + 1
	}
	return c.breaks
}
