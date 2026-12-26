package nativeutility

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ShellEscape renders GNU's shell-escape spelling of a word in the catalog's
// UTF-8 locale: as it is when a shell reads it so, and quoted otherwise.
func ShellEscape(word string) string {
	quote := word == "" || word == "{" || word == "}" || strings.HasPrefix(word, "#") || strings.HasPrefix(word, "~")
	double := true
	for pos, r := range word {
		special := strings.ContainsRune("!\"$&()*;<=?>[\\^`|", r)
		printable := printableRune(r) && (r != utf8.RuneError || strings.HasPrefix(word[pos:], string(utf8.RuneError)))
		quote = quote || !printable || special || r == ' ' || r == '\''
		prefix := pos == 0 && (r == '#' || r == '~')
		double = double && printable && !special && (prefix || !strings.ContainsRune("{}#~", r))
	}
	if !quote {
		return word
	}
	if double && strings.Contains(word, "'") {
		return "\"" + word + "\""
	}
	var out strings.Builder
	out.WriteByte('\'')
	escaped := false
	for len(word) > 0 {
		r, n := utf8.DecodeRuneInString(word)
		plain := printableRune(r) && !(r == utf8.RuneError && n == 1)
		if plain == escaped {
			if plain {
				out.WriteString("''")
			} else {
				out.WriteString("'$'")
			}
			escaped = !plain
		}
		if !plain {
			for _, b := range []byte(word[:n]) {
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
			out.WriteString(word[:n])
		}
		word = word[n:]
	}
	out.WriteByte('\'')
	return out.String()
}

func printableRune(r rune) bool {
	return unicode.IsPrint(r) || unicode.In(r, unicode.Zs, unicode.Cf, unicode.Co)
}
