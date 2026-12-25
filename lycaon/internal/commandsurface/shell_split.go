package commandsurface

import "strings"

// wordPart returns the end of the escape or the quoted region that opens at i.
// Any other character stands alone, and so does a quote that nothing closes: it
// must not hide the commands behind it.
func wordPart(s string, i int) int {
	switch s[i] {
	case '\\':
		if i+1 < len(s) && s[i+1] != '\n' && s[i+1] != '\r' {
			return i + 2
		}
	case '\'':
		if n := strings.IndexByte(s[i+1:], '\''); n >= 0 {
			return i + n + 2
		}
	case '"':
		for j := i + 1; j < len(s); j++ {
			switch s[j] {
			case '\\':
				j++
			case '"':
				return j + 1
			}
		}
	}
	return i + 1
}

// SplitCommandLines divides command text into the lines a shell reads as
// separate commands. Quotes are honored so a newline inside an argument stays
// part of it, and a trailing backslash continues the command onto the next line.
func SplitCommandLines(raw string) []string {
	var (
		out []string
		cur strings.Builder
	)
	flush := func() {
		if line := strings.Join(strings.Fields(cur.String()), " "); line != "" {
			out = append(out, line)
		}
		cur.Reset()
	}
	for i := 0; i < len(raw); {
		if raw[i] != '\n' && raw[i] != '\r' {
			end := wordPart(raw, i)
			cur.WriteString(raw[i:end])
			i = end
			continue
		}
		i++
		if text := cur.String(); trailingBackslashes(text)%2 == 1 {
			cur.Reset()
			cur.WriteString(text[:len(text)-1] + " ")
			continue
		}
		flush()
	}
	flush()
	return out
}

func trailingBackslashes(s string) int {
	n := 0
	for i := len(s) - 1; i >= 0 && s[i] == '\\'; i-- {
		n++
	}
	return n
}

// SplitExecutionGroups divides a command into its independent pipelines. Each
// still holds its own `|` stages, which SplitPipelineStages separates.
func SplitExecutionGroups(normalized string) [][]string {
	if normalized == "" {
		return nil
	}
	tokens := TokenizeShell(normalized)
	var groups [][]string
	var current []string
	flush := func() {
		if len(current) > 0 {
			groups = append(groups, current)
			current = nil
		}
	}
	for _, tok := range tokens {
		switch tok {
		case ";", "&&", "||", "&":
			flush()
		default:
			current = append(current, tok)
		}
	}
	flush()
	return groups
}

// SplitPipelineStages keeps image and command fields on one process event.
func SplitPipelineStages(tokens []string) [][]string {
	var stages [][]string
	var current []string
	flush := func() {
		if len(current) > 0 {
			stages = append(stages, current)
			current = nil
		}
	}
	for _, tok := range tokens {
		if tok == "|" {
			flush()
			continue
		}
		current = append(current, tok)
	}
	flush()
	return stages
}

// IsStageSeparator reports pipeline and list separators.
func IsStageSeparator(tok string) bool {
	switch tok {
	case "|", ";", "&&", "||":
		return true
	default:
		return false
	}
}

// IsShellOperator reports unquoted shell operators TokenizeShell isolates.
func IsShellOperator(tok string) bool {
	switch tok {
	case "|", "||", "&&", ";", "&":
		return true
	default:
		return false
	}
}

// TokenizeShell splits on whitespace and isolates unquoted shell operators.
// Quoted regions keep their surrounding quotes, and escapes their backslash.
func TokenizeShell(s string) []string {
	var out []string
	var b strings.Builder
	flush := func() {
		if b.Len() > 0 {
			out = append(out, b.String())
			b.Reset()
		}
	}
	for i := 0; i < len(s); {
		if end := wordPart(s, i); end > i+1 {
			b.WriteString(s[i:end])
			i = end
			continue
		}
		c := s[i]
		i++
		switch c {
		case ' ', '\t', '\n', '\r':
			flush()
		case '|', '&':
			flush()
			if i < len(s) && s[i] == c {
				out = append(out, string([]byte{c, c}))
				i++
			} else {
				out = append(out, string(c))
			}
		case ';':
			flush()
			out = append(out, ";")
		default:
			b.WriteByte(c)
		}
	}
	flush()
	return out
}
