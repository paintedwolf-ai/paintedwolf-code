package hostsyntax

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Python is a Python 3 expression.
type Python struct{ text string }

func (p Python) String() string { return p.text }

// PythonString renders s as a string literal. Bytes that are not UTF-8 become
// surrogate escapes, which Python's filesystem decoding maps back to the
// original bytes.
func PythonString(s string) Python {
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			fmt.Fprintf(&b, `\udc%02x`, s[i])
		case r == '\\' || r == '"':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x80 && !unicode.IsPrint(r):
			fmt.Fprintf(&b, `\x%02x`, r)
		case unicode.IsPrint(r):
			b.WriteRune(r)
		case r <= 0xffff:
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			fmt.Fprintf(&b, `\U%08x`, r)
		}
		i += size
	}
	b.WriteByte('"')
	return Python{b.String()}
}

// PythonFolderPath renders the file rel under the folder whose path the
// environment variable name holds; an empty rel names the folder itself.
func PythonFolderPath(name, rel string) Python {
	folder := "os.environ[" + PythonString(name).text + "]"
	if rel == "" {
		return Python{folder}
	}
	return Python{"os.path.join(" + folder + ", " + PythonString(rel).text + ")"}
}
