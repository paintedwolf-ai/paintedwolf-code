package privategit

import "strings"

// isConfigName reports a Git section or variable name; a variable starts with a letter.
func isConfigName(name string, variable bool) bool {
	if name == "" || (variable && !isASCIIAlpha(name[0])) {
		return false
	}
	for i := 0; i < len(name); i++ {
		if !isKeyChar(name[i]) {
			return false
		}
	}
	return true
}

// gitConfigParser follows Git's config grammar (config.c: git_parse_source, get_base_var,
// get_extended_base_var, get_value, parse_value). Input Git refuses is refused whole.
type gitConfigParser struct {
	raw []byte
	pos int
	eof bool
}

func parseGitConfig(raw []byte) ([]configEntry, error) {
	start := len(raw) - len(strings.TrimPrefix(string(raw), "\uFEFF"))
	for _, b := range raw {
		if b == 0 {
			return nil, ErrSourceConfigUnreadable
		}
	}
	p := &gitConfigParser{raw: raw, pos: start}
	header := -1
	var entries []configEntry
	base := ""
	comment := false
	for {
		c := p.next()
		if c == '\n' {
			if p.eof {
				return entries, nil
			}
			comment = false
			continue
		}
		if comment || isConfigSpace(c) {
			continue
		}
		if c == '#' || c == ';' {
			comment = true
			continue
		}
		if c == '[' {
			header = p.pos - 1
			name, ok := p.header()
			if !ok || name == "" {
				return nil, ErrSourceConfigUnreadable
			}
			base = name
			continue
		}
		// Git also reads a variable before any section header, as a key no lookup reaches.
		if !isASCIIAlpha(c) {
			return nil, ErrSourceConfigUnreadable
		}
		entry, ok := p.entry(base, c)
		if !ok {
			return nil, ErrSourceConfigUnreadable
		}
		entry.headerOffset = header
		entries = append(entries, entry)
	}
}

// next returns the next byte, reading CRLF as LF and the end of input as LF.
func (p *gitConfigParser) next() byte {
	if p.pos >= len(p.raw) {
		p.eof = true
		return '\n'
	}
	c := p.raw[p.pos]
	p.pos++
	if c == '\r' && p.pos < len(p.raw) && p.raw[p.pos] == '\n' {
		p.pos++
		return '\n'
	}
	return c
}

// header reads a section header after '[' and returns Git's dotted base name: the section
// (and a legacy dotted subsection) lowercased, a quoted subsection as written.
func (p *gitConfigParser) header() (string, bool) {
	var name strings.Builder
	for {
		c := p.next()
		if p.eof {
			return "", false
		}
		if c == ']' {
			return name.String(), true
		}
		if isConfigSpace(c) {
			return p.extendedHeader(&name, c)
		}
		if !isKeyChar(c) && c != '.' {
			return "", false
		}
		name.WriteByte(asciiLower(c))
	}
}

func (p *gitConfigParser) extendedHeader(name *strings.Builder, c byte) (string, bool) {
	for isConfigSpace(c) {
		if c == '\n' {
			return "", false
		}
		c = p.next()
	}
	if c != '"' {
		return "", false
	}
	name.WriteByte('.')
	for {
		c = p.next()
		if c == '\n' {
			return "", false
		}
		if c == '"' {
			break
		}
		if c == '\\' {
			if c = p.next(); c == '\n' {
				return "", false
			}
		}
		name.WriteByte(c)
	}
	if p.next() != ']' {
		return "", false
	}
	return name.String(), true
}

// entry reads one variable whose first letter is first; it consumes the line's end.
func (p *gitConfigParser) entry(base string, first byte) (configEntry, bool) {
	variable := []byte{asciiLower(first)}
	c := p.next()
	for !p.eof && isKeyChar(c) {
		variable = append(variable, asciiLower(c))
		c = p.next()
	}
	for c == ' ' || c == '\t' {
		c = p.next()
	}
	section, subsection, hasSubsection := strings.Cut(base, ".")
	e := configEntry{section: section, subsection: subsection, hasSubsection: hasSubsection, variable: string(variable)}
	if c == '\n' {
		return e, true
	}
	if c != '=' {
		return configEntry{}, false
	}
	value, ok := p.value()
	if !ok {
		return configEntry{}, false
	}
	e.value, e.hasValue = value, true
	return e, true
}

func (p *gitConfigParser) value() (string, bool) {
	var value []byte
	quote, comment := false, false
	trim := -1
	for {
		c := p.next()
		if c == '\n' {
			if quote {
				return "", false
			}
			if trim >= 0 {
				value = value[:trim]
			}
			return string(value), true
		}
		if comment {
			continue
		}
		if isConfigSpace(c) && !quote {
			if trim < 0 {
				trim = len(value)
			}
			if len(value) > 0 {
				value = append(value, c)
			}
			continue
		}
		if !quote && (c == ';' || c == '#') {
			comment = true
			continue
		}
		trim = -1
		if c == '\\' {
			switch c = p.next(); c {
			case '\n':
				continue
			case 't':
				c = '\t'
			case 'b':
				c = '\b'
			case 'n':
				c = '\n'
			case '\\', '"':
			default:
				return "", false
			}
			value = append(value, c)
			continue
		}
		if c == '"' {
			quote = !quote
			continue
		}
		value = append(value, c)
	}
}

// isConfigSpace is Git's isspace, which excludes vertical tab and form feed.
func isConfigSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

func isASCIIAlpha(c byte) bool { return (c|0x20) >= 'a' && (c|0x20) <= 'z' }

func isKeyChar(c byte) bool { return isASCIIAlpha(c) || (c >= '0' && c <= '9') || c == '-' }

func asciiLower(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		return c + ('a' - 'A')
	}
	return c
}
