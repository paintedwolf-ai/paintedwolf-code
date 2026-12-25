package literal

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// statQuote renders GNU's shell-escape spelling in the catalog's UTF-8 locale.
func statQuote(name string) string {
	quote := name == "" || name == "{" || name == "}" || strings.HasPrefix(name, "#") || strings.HasPrefix(name, "~")
	double := true
	for pos, r := range name {
		special := strings.ContainsRune("!\"$&()*;<=?>[\\^`|", r)
		printable := statPrintable(r) && (r != utf8.RuneError || strings.HasPrefix(name[pos:], string(utf8.RuneError)))
		quote = quote || !printable || special || r == ' ' || r == '\''
		prefix := pos == 0 && (r == '#' || r == '~')
		double = double && printable && !special && (prefix || !strings.ContainsRune("{}#~", r))
	}
	if !quote {
		return name
	}
	if double && strings.Contains(name, "'") {
		return "\"" + name + "\""
	}
	var out strings.Builder
	out.WriteByte('\'')
	escaped := false
	for len(name) > 0 {
		r, n := utf8.DecodeRuneInString(name)
		plain := statPrintable(r) && !(r == utf8.RuneError && n == 1)
		if plain == escaped {
			if plain {
				out.WriteString("''")
			} else {
				out.WriteString("'$'")
			}
			escaped = !plain
		}
		if !plain {
			for _, b := range []byte(name[:n]) {
				if i := strings.IndexByte("\a\b\t\n\v\f\r", b); i >= 0 {
					out.WriteByte('\\')
					out.WriteByte("abtnvfr"[i])
				} else {
					fmt.Fprintf(&out, "\\%03o", b)
				}
			}
		} else if r == '\'' {
			out.WriteString(`'\''`)
		} else {
			out.WriteString(name[:n])
		}
		name = name[n:]
	}
	out.WriteByte('\'')
	return out.String()
}

func statPrintable(r rune) bool {
	return unicode.IsPrint(r) || unicode.In(r, unicode.Zs, unicode.Cf, unicode.Co)
}
