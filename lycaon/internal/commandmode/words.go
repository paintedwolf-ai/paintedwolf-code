package commandmode

import "strings"

// ByteRole is what a shell makes of one byte of a command line.
type ByteRole uint8

const (
	// Plain is an unquoted byte, which may separate words or statements.
	Plain ByteRole = iota
	// Literal is a quoted or escaped byte of a word.
	Literal
	// Mark is a quote or a backslash that the shell removes.
	Mark
)

// ScanShell reports the role of every byte of text. Expansions stay in place.
func ScanShell(text string, visit func(at int, role ByteRole)) {
	var quote byte
	for i := 0; i < len(text); i++ {
		c := text[i]
		switch {
		case c == '\\' && quote != '\'' && i+1 < len(text) && (quote == 0 || strings.IndexByte("$`\"\\", text[i+1]) >= 0):
			visit(i, Mark)
			i++
			visit(i, Literal)
		case quote == 0 && (c == '\'' || c == '"'):
			quote = c
			visit(i, Mark)
		case quote != 0 && c == quote:
			quote = 0
			visit(i, Mark)
		case quote != 0:
			visit(i, Literal)
		default:
			visit(i, Plain)
		}
	}
}

// Words splits one command into its words as a shell does, without expanding
// them.
func Words(command string) []string {
	var words []string
	var word strings.Builder
	open := false
	end := func() {
		if open {
			words = append(words, word.String())
			word.Reset()
			open = false
		}
	}
	ScanShell(command, func(at int, role ByteRole) {
		c := command[at]
		if role == Plain && (c == ' ' || c == '\t') {
			end()
			return
		}
		open = true
		if role != Mark {
			word.WriteByte(c)
		}
	})
	end()
	return words
}
