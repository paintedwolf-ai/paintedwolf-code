package graph

import (
	"iter"
	"slices"
	"strings"
	"unicode"

	"github.com/lycaon/lycaon/internal/recognition"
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

// readLoss collects the text that the parser could not read.
func (u *unit) readLoss(unread [][2]int) {
	if !u.malformed {
		return
	}
	u.loss = &loss{}
	for _, span := range unread {
		u.loss.read(u.text[span[0]:span[1]])
	}
	for i, n := range u.nodes {
		if n.Fault == recognition.Error {
			u.loss.read(u.raw(i))
		}
	}
}

// faults gives recognition the shape of a unit. A token that the parser added
// is no node of the unit; its number is the complement of its index.
type faults struct{ u *unit }

func (f faults) Parent(i int) (int, bool) {
	if i < 0 {
		return f.u.added[^i].Parent, true
	}
	p := f.u.nodes[i].Parent
	return p, p >= 0
}

func (f faults) Children(i int) iter.Seq[int] {
	return func(yield func(int) bool) {
		if i < 0 {
			return
		}
		for j := f.u.first[i]; j != 0; j = f.u.next[j] {
			if !yield(j) {
				return
			}
		}
		for k, token := range f.u.added {
			if token.Parent == i && !yield(^k) {
				return
			}
		}
	}
}

func (f faults) Fault(i int) recognition.Fault {
	if i < 0 {
		return recognition.Missing
	}
	return f.u.nodes[i].Fault
}

func (f faults) Span(i int) (start, end int) {
	if i < 0 {
		return f.u.added[^i].At, f.u.added[^i].At
	}
	return f.u.nodes[i].Start, f.u.nodes[i].End
}

// unread reports a node inside an error.
func (u *unit) unread(i int) bool { return u.faulty && recognition.Inside(faults{u}, i) }

// recognizedScope decides for a function that no tag names, as the notes do
// for one with a tag.
func (u *unit) recognizedScope(i int) bool {
	if !u.faulty {
		return true
	}
	var body *int
	if b := u.functionBody(i); b > 0 {
		body = &b
	}
	return recognition.Definition(faults{u}, i, i, body)
}

func (u *unit) recognizedCall(i int) bool {
	return !u.faulty || recognition.Call(faults{u}, i, u.calledNode(i))
}

// calledNode is the last word of a callee, or the call itself when the callee
// is computed.
func (u *unit) calledNode(i int) int {
	j := u.callee(i)
	if j <= 0 || u.computed(j) {
		return i
	}
	for {
		last := 0
		for c := u.first[j]; c != 0; c = u.next[c] {
			if u.nodes[c].End == u.nodes[j].End {
				last = c
			}
		}
		if last == 0 {
			return j
		}
		j = last
	}
}

// argumentsUnread reports a call whose arguments cannot be counted.
func (u *unit) argumentsUnread(i int) bool {
	for j := u.first[i]; j != 0; j = u.next[j] {
		for child := range (faults{u}).Children(j) {
			if (faults{u}).Fault(child) != recognition.Whole {
				return true
			}
		}
	}
	return false
}

// settle keeps a reference of a file with a syntax error only when the lost
// text cannot change what it names.
func (d *document) settle(i int, c callReference) callReference {
	u := d.unit
	if !u.malformed || c.deferred.kind == deferNone && len(c.options) == 0 && c.basis != relation.ReasonUnresolvedTarget {
		return c
	}
	if c.basis == relation.ReasonUnresolvedTarget || u.loss.rebinds() || u.argumentsUnread(i) || slices.ContainsFunc(strings.Split(c.target, "."), u.loss.hides) {
		return callReference{target: c.target, args: c.args, basis: relation.ReasonParseRecovery}
	}
	return c
}

// lastSegment is the member that a dotted module path ends in.
func lastSegment(module string) string {
	return module[strings.LastIndexByte(module, '.')+1:]
}
