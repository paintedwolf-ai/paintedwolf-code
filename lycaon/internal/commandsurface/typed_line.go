package commandsurface

import "github.com/lycaon/lycaon/internal/ptyinput"

const (
	// MaxTypedCommandBytes bounds a command that is not finished yet.
	MaxTypedCommandBytes = 64 << 10
	// maxOpenQuoteBytes bounds the lines kept because a quote is open. Prose
	// typed into a program that is no shell leaves one open at an apostrophe.
	maxOpenQuoteBytes = 8 << 10
)

// TypedLine is what a terminal has received of a command that is not finished.
type TypedLine struct {
	// Before holds earlier lines of the same command, each with its newline.
	Before string
	// Line is the one no Enter has ended.
	ptyinput.Line
}

// TooLong reports a command beyond what the host keeps.
func (l TypedLine) TooLong() bool { return len(l.Before)+len(l.Text) > MaxTypedCommandBytes }

// Input writes the line, followed by more input, as keystrokes.
func (l TypedLine) Input(more string) string {
	return ptyinput.QuoteLiteral(l.Before+l.Text) + more
}

// Type returns what is unfinished once input has followed the line.
func (l TypedLine) Type(input string) TypedLine {
	rendering := ptyinput.Render(l.Line, input)
	before := l.Before
	if rendering.Interrupted {
		before = ""
	}
	for _, line := range rendering.Finished[rendering.Fresh:] {
		before += line.Text + "\n"
	}
	return TypedLine{Before: openCommand(before), Line: rendering.Unfinished}
}

// openCommand returns the lines at the end of text whose command goes on, or
// nothing when its last line ended one. Of a long quoted text only the open quote
// is kept.
func openCommand(text string) string {
	start := 0
	for i := 0; i < len(text); {
		c := text[i]
		end := wordPart(text, i)
		switch {
		case (c == '\'' || c == '"') && end == i+1:
			if len(text)-start > maxOpenQuoteBytes {
				return string(c) + "\n"
			}
			return text[start:]
		case c == '\n':
			if trailingBackslashes(text[start:i])%2 == 0 {
				start = i + 1
			}
		}
		i = end
	}
	return text[start:]
}
