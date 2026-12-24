package ptyinput

import (
	"strings"
	"unicode/utf8"
)

// Line is one line of typed text.
type Line struct {
	Text string
	// Changed reports a key on the line whose effect only the program knows,
	// such as completion, history or cursor movement.
	Changed bool
}

// Rendering is terminal input as the program at the other end receives it, with
// basic line discipline edits applied.
type Rendering struct {
	// Finished holds the lines that Enter ended.
	Finished []Line
	// Interrupted reports an interrupt, and Fresh the finished lines before the
	// last one: nothing typed before it belongs to what follows.
	Interrupted bool
	Fresh       int
	// Unfinished is the line that no Enter has ended.
	Unfinished Line
}

// Render applies input to an unfinished line. Braces that name no control
// token, such as those of a secret reference, stay literal and leave the tokens
// around them working.
func Render(unfinished Line, input string) Rendering {
	var out Rendering
	cur, changed := []byte(unfinished.Text), unfinished.Changed
	expanded := expandKnownTokens(input)
	for i := 0; i < len(expanded); i++ {
		c := expanded[i]
		switch {
		case c == '\r' || c == '\n':
			out.Finished = append(out.Finished, Line{string(cur), changed})
			cur, changed = cur[:0], false
		case c == 0x0f: // Ctrl-O runs the line and brings up another from the history
			out.Finished = append(out.Finished, Line{string(cur), changed})
			cur, changed = cur[:0], true
		case c == 0x7f || c == 0x08:
			cur = trimLastRune(cur)
		case c == 0x15: // Ctrl-U kills the line
			cur = cur[:0]
		case c == 0x17: // Ctrl-W erases the last word
			cur = trimLastWord(cur)
		case c == 0x03: // Ctrl-C discards what was typed
			cur, changed = cur[:0], false
			out.Interrupted, out.Fresh = true, len(out.Finished)
		case c == 0x1b:
			i += escapeSequenceLength(expanded[i:]) - 1
			changed = true
		case c == '\t':
			// Completion expands in the shell. A space keeps token boundaries
			// intact without inventing the text the shell would insert.
			cur = append(cur, ' ')
			changed = true
		case c == 0x04 || c == 0x0c: // end of input, redraw
		case c < 0x20:
			changed = true
		default:
			cur = append(cur, c)
		}
	}
	out.Unfinished = Line{string(cur), changed}
	return out
}

// DecodeLines returns the lines of terminal input that hold text, the
// unfinished one included.
func DecodeLines(input string) []string {
	rendering := Render(Line{}, input)
	var lines []string
	for _, line := range append(rendering.Finished, rendering.Unfinished) {
		if text := strings.TrimSpace(line.Text); text != "" {
			lines = append(lines, text)
		}
	}
	return lines
}

func expandKnownTokens(input string) []byte {
	out := make([]byte, 0, len(input))
	for i := 0; i < len(input); {
		if input[i] == '{' {
			if end := strings.IndexByte(input[i:], '}'); end > 1 {
				if sequence, ok := controlTokenBytes(input[i+1 : i+end]); ok {
					out = append(out, sequence...)
					i += end + 1
					continue
				}
			}
		}
		out = append(out, input[i])
		i++
	}
	return out
}

// escapeSequenceLength reports how many bytes the escape sequence at the start of
// b occupies. CSI and SS3 sequences run to their final byte; anything else is the
// escape plus the byte it introduces.
func escapeSequenceLength(b []byte) int {
	if len(b) < 2 || b[1] < 0x20 {
		return 1
	}
	if b[1] != '[' && b[1] != 'O' {
		return 2
	}
	for i := 2; i < len(b); i++ {
		if b[i] < 0x20 {
			return i
		}
		if b[i] >= '@' && b[i] <= '~' {
			return i + 1
		}
	}
	return len(b)
}

func trimLastRune(b []byte) []byte {
	if len(b) == 0 {
		return b
	}
	_, size := utf8.DecodeLastRune(b)
	return b[:len(b)-size]
}

func trimLastWord(b []byte) []byte {
	end := len(b)
	for end > 0 && b[end-1] == ' ' {
		end--
	}
	for end > 0 && b[end-1] != ' ' {
		end--
	}
	return b[:end]
}
