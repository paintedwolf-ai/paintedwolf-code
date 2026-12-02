package secretmatch

import "strings"

// DecodeURLText decodes valid percent escapes independently, retaining every
// malformed escape as written. Query convention also reads a plus as a space.
func DecodeURLText(text string, query bool) string {
	var out strings.Builder
	start := 0
	for i := 0; i < len(text); i++ {
		end := i + 1
		var decoded byte
		switch {
		case text[i] == '%' && i+2 < len(text):
			hi, lo := hexDigit(text[i+1]), hexDigit(text[i+2])
			if hi > 15 || lo > 15 {
				continue
			}
			decoded = hi<<4 | lo
			end += 2
		case query && text[i] == '+':
			decoded = ' '
		default:
			continue
		}
		out.WriteString(text[start:i])
		out.WriteByte(decoded)
		start = end
		i = end - 1
	}
	if start == 0 {
		return text
	}
	out.WriteString(text[start:])
	return out.String()
}

func hexDigit(c byte) byte {
	switch {
	case c >= '0' && c <= '9':
		return c - '0'
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10
	default:
		return 255
	}
}
