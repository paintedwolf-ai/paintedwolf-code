package toolreach

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/projectroot"
)

// PythonPath renders a session address such as "@output/rel" as a Python
// expression for the same file, read through the folder variable the python
// tool exports. It refuses other words and absolute remainders, which
// os.path.join would resolve outside the folder.
func PythonPath(address string) (string, bool) {
	area, rel, ok := projectroot.SessionAddress(address)
	if !ok || strings.HasPrefix(rel, "/") {
		return "", false
	}
	folder := "os.environ[" + pythonString(area) + "]"
	if rel == "" {
		return folder, true
	}
	return "os.path.join(" + folder + ", " + pythonString(rel) + ")", true
}

// pythonString renders s as a Python 3 string literal. Bytes that are not
// UTF-8 become surrogate escapes, which Python's filesystem encoding maps back
// to the original bytes.
func pythonString(s string) string {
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
	return b.String()
}
