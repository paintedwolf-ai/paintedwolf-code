package graph

import (
	"slices"
	"strings"
	"unicode"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// loss is what the parser could not read of a file with a syntax error. A
// declaration in it is unknown, so it can take a name that the rest of the
// file or project seems to settle.
type loss struct {
	words map[string]bool
	// imports is set when the lost text can bring in names it does not spell.
	imports bool
}

// importWords begin the forms that bind names from elsewhere.
const importWords = "import from use using include require load open source library alias extern export"

func (l *loss) read(text string) {
	for word := range strings.FieldsFuncSeq(text, func(r rune) bool { return !wordRune(r) }) {
		if l.words[word] {
			continue
		}
		if l.words == nil {
			l.words = map[string]bool{}
		}
		l.words[strings.Clone(word)] = true
		l.imports = l.imports || has(importWords, strings.ToLower(strings.TrimLeft(word, "@")))
	}
}

func wordRune(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) }

// hides reports whether the lost text can declare a name. Only a name it does
// not spell is certain. A nil loss is a file with nothing known about it.
func (l *loss) hides(name string) bool {
	if l == nil || name == "" {
		return true
	}
	parts := strings.FieldsFunc(name, func(r rune) bool { return !wordRune(r) })
	for _, part := range parts {
		if !l.words[part] {
			return false
		}
	}
	return true
}

// rebinds reports whether the lost text can bring in names it does not spell.
func (l *loss) rebinds() bool { return l == nil || l.imports }

func (l *loss) bytes() int64 {
	if l == nil {
		return 0
	}
	n := int64(64)
	for word := range l.words {
		n += int64(48 + len(word))
	}
	return n
}

// markLost records the nodes and the text that the parser could not read.
func (u *unit) markLost() {
	if !u.malformed {
		return
	}
	u.loss = &loss{}
	u.lost = make([]bool, len(u.nodes))
	for i, n := range u.nodes {
		inside := n.Parent >= 0 && u.lost[n.Parent]
		u.lost[i] = inside || n.Kind == "ERROR"
		if u.lost[i] && !inside {
			u.loss.read(u.raw(i))
		}
	}
}

// unread reports a node inside an error.
func (u *unit) unread(i int) bool { return u.malformed && u.lost[i] }

// headerUnread reports a declaration with an error before its body, whose name
// and parameters are therefore unknown.
func (u *unit) headerUnread(i int) bool {
	if !u.malformed {
		return false
	}
	end := u.nodes[i].End
	if body := u.functionBody(i); body > 0 {
		end = u.nodes[body].Start
	}
	for j := i + 1; j < len(u.nodes) && u.nodes[j].Start < end; j++ {
		if u.nodes[j].Kind == "ERROR" {
			return true
		}
	}
	return false
}

// settle keeps a reference of a file with a syntax error only when the lost
// text cannot change what it names.
func (d *document) settle(c callReference) callReference {
	u := d.unit
	if !u.malformed || c.deferred.kind == deferNone && len(c.options) == 0 && c.basis != relation.ReasonUnresolvedTarget {
		return c
	}
	if c.basis == relation.ReasonUnresolvedTarget || u.loss.rebinds() || slices.ContainsFunc(strings.Split(c.target, "."), u.loss.hides) {
		return callReference{target: c.target, args: c.args, basis: relation.ReasonParseRecovery}
	}
	return c
}

// lastSegment is the member that a dotted module path ends in.
func lastSegment(module string) string {
	return module[strings.LastIndexByte(module, '.')+1:]
}
