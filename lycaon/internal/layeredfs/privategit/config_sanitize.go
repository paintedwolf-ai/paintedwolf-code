package privategit

import (
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/config"
)

// ErrSourceConfigUnreadable reports a source config that Git itself would refuse.
var ErrSourceConfigUnreadable = errors.New("privategit: source repository config is not valid Git config")

// privateGitBaseConfig is the host's own setting for every private repository.
// A view's files carry the source's size and modification time but their own inode and change
// time, so the index trusts only the first two; otherwise a worker's first status reads every file.
// Git still re-reads an entry whose time is not older than the index, so an edit in the second the
// index was written is caught. A change that keeps both the size and the whole-second time, such as
// a same-size replacement that restores the old timestamp, is not.
const privateGitBaseConfig = "[core]\n\tbare = false\n\tlogallrefupdates = true\n\tcheckStat = minimal\n\ttrustctime = false\n[gc]\n\tauto = 0\n"

// SanitizeGitConfig rewrites a source repository's config for a private repository: it keeps
// only the keys config.PrivateGitConfig allows, written out afresh, then the host's base settings.
func SanitizeGitConfig(raw []byte) ([]byte, error) {
	allowed, err := privateGitConfigAllowlist()
	if err != nil {
		return nil, err
	}
	entries, err := parseGitConfig(raw)
	if err != nil {
		return nil, err
	}
	var out strings.Builder
	var section, subsection string
	open := false
	for _, e := range entries {
		if !allowed.admits(e) {
			continue
		}
		if !open || e.section != section || e.subsection != subsection {
			section, subsection, open = e.section, e.subsection, true
			out.WriteString(configHeader(section, subsection))
		}
		out.WriteString("\t" + e.variable)
		if e.hasValue {
			out.WriteString(" = " + quoteConfigValue(e.value))
		}
		out.WriteByte('\n')
	}
	out.WriteString(privateGitBaseConfig)
	return []byte(out.String()), nil
}

type configEntry struct {
	section, subsection, variable string
	value                         string
	hasValue                      bool
}

// configAllowlist holds lowercase section.variable keys, with and without a subsection.
type configAllowlist struct {
	plain       map[string]bool
	subsections map[string]bool
}

func (a configAllowlist) admits(e configEntry) bool {
	key := e.section + "." + e.variable
	if e.subsection == "" {
		return a.plain[key]
	}
	return a.subsections[key]
}

type privateGitConfigFile struct {
	Version int `yaml:"version"`
	Groups  []struct {
		Reason string   `yaml:"reason"`
		Keys   []string `yaml:"keys"`
	} `yaml:"groups"`
}

// subsectionPlaceholder is Git's documented spelling of a named subsection.
const subsectionPlaceholder = "<name>"

var privateGitConfigAllowlist = sync.OnceValues(func() (configAllowlist, error) {
	raw, err := config.Read(config.PrivateGitConfig)
	if err != nil {
		return configAllowlist{}, fmt.Errorf("privategit: config allowlist: %w", err)
	}
	return parsePrivateGitConfigAllowlist(raw)
})

func parsePrivateGitConfigAllowlist(raw []byte) (configAllowlist, error) {
	var file privateGitConfigFile
	if err := config.DecodeYAML(raw, &file); err != nil {
		return configAllowlist{}, fmt.Errorf("privategit: config allowlist: %w", err)
	}
	if file.Version != 1 {
		return configAllowlist{}, fmt.Errorf("privategit: config allowlist version %d is not supported", file.Version)
	}
	list := configAllowlist{plain: map[string]bool{}, subsections: map[string]bool{}}
	for _, group := range file.Groups {
		if strings.TrimSpace(group.Reason) == "" {
			return configAllowlist{}, errors.New("privategit: config allowlist group needs a reason")
		}
		for _, key := range group.Keys {
			parts := strings.Split(key, ".")
			target := list.plain
			switch {
			case len(parts) == 3 && parts[1] == subsectionPlaceholder:
				target = list.subsections
				parts = []string{parts[0], parts[2]}
			case len(parts) != 2:
				return configAllowlist{}, fmt.Errorf("privategit: config allowlist key %q is not section.variable or section.<name>.variable", key)
			}
			if !isConfigName(parts[0], false) || !isConfigName(parts[1], true) || strings.ToLower(key) != key {
				return configAllowlist{}, fmt.Errorf("privategit: config allowlist key %q is not a lowercase Git key", key)
			}
			flat := parts[0] + "." + parts[1]
			if target[flat] {
				return configAllowlist{}, fmt.Errorf("privategit: config allowlist key %q is listed twice", key)
			}
			target[flat] = true
		}
	}
	return list, nil
}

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

func configHeader(section, subsection string) string {
	if subsection == "" {
		return "[" + section + "]\n"
	}
	return "[" + section + " \"" + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(subsection) + "\"]\n"
}

func quoteConfigValue(value string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\t", `\t`, "\b", `\b`).Replace(value) + `"`
}

// gitConfigParser follows Git's config grammar (config.c: git_parse_source, get_base_var,
// get_extended_base_var, get_value, parse_value). Input Git refuses is refused whole.
type gitConfigParser struct {
	raw []byte
	pos int
	eof bool
}

func parseGitConfig(raw []byte) ([]configEntry, error) {
	raw = []byte(strings.TrimPrefix(string(raw), "\uFEFF"))
	for _, b := range raw {
		if b == 0 {
			return nil, ErrSourceConfigUnreadable
		}
	}
	p := &gitConfigParser{raw: raw}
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
			name, ok := p.header()
			if !ok || name == "" {
				return nil, ErrSourceConfigUnreadable
			}
			base = name
			continue
		}
		if !isASCIIAlpha(c) || base == "" {
			return nil, ErrSourceConfigUnreadable
		}
		entry, ok := p.entry(base, c)
		if !ok {
			return nil, ErrSourceConfigUnreadable
		}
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
	section, subsection, _ := strings.Cut(base, ".")
	e := configEntry{section: section, subsection: subsection, variable: string(variable)}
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

func isConfigSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\v' || c == '\f' || c == '\r'
}

func isASCIIAlpha(c byte) bool { return (c|0x20) >= 'a' && (c|0x20) <= 'z' }

func isKeyChar(c byte) bool { return isASCIIAlpha(c) || (c >= '0' && c <= '9') || c == '-' }

func asciiLower(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		return c + ('a' - 'A')
	}
	return c
}
