package hostsyntax

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// GNUShellEscape renders name the way GNU coreutils' shell-escape quoting style
// does in a UTF-8 locale (stat's %N since 9.12): bare unless it needs quoting,
// then printable text in single quotes, other bytes as $'...' escapes, and
// double quotes when the only special character is a single quote.
func GNUShellEscape(name string) string {
	if name == "" {
		return "''"
	}
	if !gnuNeedsQuotes(name) && allPrintable(name) {
		return name
	}
	if doubleQuotable(name) {
		return `"` + name + `"`
	}
	var b strings.Builder
	open := false
	escaped := false
	for i := 0; i < len(name); {
		r, size := utf8.DecodeRuneInString(name[i:])
		if (r == utf8.RuneError && size == 1) || !gnuPrintable(r) {
			if open {
				b.WriteByte('\'')
				open = false
			} else if b.Len() == 0 {
				b.WriteString("''")
			}
			if !escaped {
				b.WriteString("$'")
				escaped = true
			}
			for _, c := range []byte(name[i : i+size]) {
				b.WriteString(gnuEscape(c))
			}
			i += size
			continue
		}
		if escaped {
			b.WriteByte('\'')
			escaped = false
		}
		if !open {
			b.WriteByte('\'')
			open = true
		}
		if r == '\'' {
			b.WriteString(`'\''`)
		} else {
			b.WriteString(name[i : i+size])
		}
		i += size
	}
	if open || escaped {
		b.WriteByte('\'')
	}
	return b.String()
}

// GNUShellQuote renders name the way GNU coreutils' shell quoting style does
// (diff's command headers): bare unless a byte is special to the shell, then
// single-quoted with every other byte, controls and invalid bytes included,
// written as is; double quotes when "'" is the only special character.
func GNUShellQuote(name string) string {
	if name == "" {
		return "''"
	}
	if !gnuNeedsQuotes(name) {
		return name
	}
	if doubleQuotable(name) {
		return `"` + name + `"`
	}
	return singleQuote(name)
}

func gnuNeedsQuotes(name string) bool {
	if name == "{" || name == "}" || name[0] == '#' || name[0] == '~' {
		return true
	}
	return strings.ContainsAny(name, " !\"$&'()*;<=>?[\\^`|\n\r\t")
}

// doubleQuotable reports whether GNU puts name in double quotes: "'" is its
// only special character. A leading "#" or "~" does not count.
func doubleQuotable(name string) bool {
	return strings.Contains(name, "'") && !strings.ContainsAny(name, "!\"$&()*;<=>?[\\^`{|}") &&
		!strings.ContainsAny(name[1:], "#~") && allPrintable(name)
}

func allPrintable(s string) bool {
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if (r == utf8.RuneError && size == 1) || !gnuPrintable(r) {
			return false
		}
		i += size
	}
	return true
}

// gnuPrintable follows glibc's UTF-8 classification: assigned characters other
// than controls and the line and paragraph separators.
func gnuPrintable(r rune) bool {
	if r < 0x20 || r == 0x7f || unicode.In(r, unicode.Cc, unicode.Zl, unicode.Zp, unicode.Cs) {
		return false
	}
	return unicode.In(r, unicode.L, unicode.M, unicode.N, unicode.P, unicode.S, unicode.Zs, unicode.Cf, unicode.Co)
}

func gnuEscape(c byte) string {
	switch c {
	case '\a':
		return `\a`
	case '\b':
		return `\b`
	case '\f':
		return `\f`
	case '\n':
		return `\n`
	case '\r':
		return `\r`
	case '\t':
		return `\t`
	case '\v':
		return `\v`
	}
	return fmt.Sprintf(`\%03o`, c)
}
