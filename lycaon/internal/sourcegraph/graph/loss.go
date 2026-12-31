package graph

import (
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/callform"
	"github.com/lycaon/lycaon/internal/sourcegraph/filefacts"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// loss is what the parser could not read of a file with a syntax error. A
// declaration in it is unknown, so it can take a name that the rest of the
// file or project seems to settle.
type loss struct {
	words map[string]bool
	// imports is set when the lost text can bring in names it does not spell.
	imports bool
	// unread stands in for the text of a file that is not read yet. It is asked
	// for the names of a declaration and of what the declaration is in.
	unread func(name, module string) bool
}

// importWords begin the forms that bind names from elsewhere.
const importWords = "import from use using include require load open source library alias extern export"

func lossWordKey(word string) string { return fingerprint("loss", word) }

func (l *loss) read(text string) {
	for word := range strings.FieldsFuncSeq(text, func(r rune) bool { return !filefacts.WordRune(r) }) {
		key := lossWordKey(word)
		if l.words[key] {
			continue
		}
		if l.words == nil {
			l.words = map[string]bool{}
		}
		l.words[key] = true
		l.imports = l.imports || has(importWords, strings.ToLower(strings.TrimLeft(word, "@")))
	}
}

// record gives the stored form of a loss.
func (l *loss) record() ([]string, bool) { return slices.Sorted(maps.Keys(l.words)), l.imports }

// recordedLoss is the loss that record gave.
func recordedLoss(words []string, imports bool) *loss {
	l := &loss{imports: imports, words: make(map[string]bool, len(words))}
	for _, word := range words {
		l.words[word] = true
	}
	return l
}

// hides reports whether the lost text can declare a name. Only a name it does
// not spell is certain. A nil loss is a file with nothing known about it.
func (l *loss) hides(name string) bool {
	if l == nil || name == "" {
		return true
	}
	if l.unread != nil {
		return l.unread(name, "")
	}
	parts := strings.FieldsFunc(name, func(r rune) bool { return !filefacts.WordRune(r) })
	for _, part := range parts {
		if !l.words[lossWordKey(part)] {
			return false
		}
	}
	return true
}

// rebinds reports whether the lost text can bring in names it does not spell.
func (l *loss) rebinds() bool { return l == nil || l.unread != nil || l.imports }

// pythonPathLoss bounds the module names an unread or omitted Python file can
// declare to the dotted suffixes allowed by its path, regardless of which
// ancestor directories hold package markers.
func pythonPathLoss(rel string) *loss {
	base := strings.TrimSuffix(rel, path.Ext(rel))
	parts := strings.Split(base, "/")
	if len(parts) > 0 && parts[len(parts)-1] == "__init__" {
		parts = parts[:len(parts)-1]
	}
	allowed := make(map[string]bool, len(parts))
	for i := range parts {
		if parts[i] == "" {
			continue
		}
		allowed[strings.Join(parts[i:], ".")] = true
	}
	return &loss{unread: func(_, module string) bool {
		if module == "" {
			return true
		}
		return allowed[module]
	}}
}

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

// readLoss collects the text that the parser could not read. The name in a
// broken header and the callee of a call that does not count are part of it. A
// declaration or call inside an error is known, but what surrounds it is not,
// so all text of an error is lost.
func (u *unit) readLoss(unread [][2]int) {
	if !u.malformed {
		return
	}
	u.loss = &loss{}
	for _, span := range unread {
		u.loss.read(u.text[span[0]:span[1]])
	}
	calls, end := providers[u.file.Lang], 0
	for i, n := range u.nodes {
		switch {
		case n.Start < end:
		case u.fault(i):
			u.loss.read(u.around(n))
			end = n.End
		case n.Damage&callform.Header != 0:
			u.loss.read(u.header(i))
		case calls.call(n.Kind) && !u.recognizedCall(i):
			u.loss.read(u.raw(max(i, u.callee(i))))
		}
	}
}

// around is the text of an error with the words it touches. An error can begin
// after the name of a broken declaration.
func (u *unit) around(n Node) string {
	before := strings.TrimRight(u.text[:n.Start], " \t")
	before = strings.TrimRightFunc(before, filefacts.WordRune)
	after := strings.TrimLeft(u.text[n.End:], " \t")
	after = strings.TrimLeftFunc(after, filefacts.WordRune)
	return u.text[len(before) : len(u.text)-len(after)]
}

// header is the text of a declaration up to its body.
func (u *unit) header(i int) string {
	if body := u.field(i, "body"); body > 0 {
		return u.text[u.nodes[i].Start:u.nodes[body].Start]
	}
	return u.raw(i)
}

// fault reports a node that is an error itself.
func (u *unit) fault(i int) bool { return u.nodes[i].Damage&callform.Lost != 0 }

// recognizedCall gives callform the way from the last word of the callee up to
// the call.
func (u *unit) recognizedCall(i int) bool {
	if !u.damaged {
		return true
	}
	return callform.Counts(func(yield func(callform.Damage) bool) {
		for n := u.calledNode(i); n > i; n = u.nodes[n].Parent {
			if !yield(u.nodes[n].Damage) {
				return
			}
		}
		yield(u.nodes[i].Damage)
	})
}

// calledNode is the last word of a callee, or the call itself when the callee
// ends in something else.
func (u *unit) calledNode(i int) int {
	calls := providers[u.file.Lang]
	j := u.callee(i)
	if j <= 0 {
		return i
	}
	for {
		if kind := u.nodes[j].Kind; calls.call(kind) || calls.function(kind) {
			return i
		}
		last := 0
		for c := u.first[j]; c != 0; c = u.next[c] {
			next := u.next[c]
			generic := next != 0 && u.nodes[next].End == u.nodes[j].End && strings.Contains(u.nodes[next].Kind, "argument")
			if generic || u.nodes[c].End == u.nodes[j].End && last == 0 {
				last = c
			}
		}
		if last == 0 {
			break
		}
		j = last
	}
	if u.computed(j) {
		return i
	}
	return j
}

// argumentsUnread reports a call whose arguments cannot be counted.
func (u *unit) argumentsUnread(i int) bool {
	for j := u.first[i]; j != 0; j = u.next[j] {
		if u.nodes[j].Damage&(callform.Lost|callform.Split) != 0 {
			return true
		}
	}
	return false
}

// obscures reports whether the lost text can change what a name refers to.
func (u *unit) obscures(target string) bool {
	return u.malformed && (u.loss.rebinds() || slices.ContainsFunc(strings.Split(target, "."), u.loss.hides))
}

// settle keeps a reference of a file with a syntax error only when the lost
// text cannot change what it names.
func (d *document) settle(i int, c callReference) callReference {
	u := d.unit
	if !u.malformed || c.deferred.kind == deferNone && len(c.options) == 0 && c.basis != relation.ReasonUnresolvedTarget {
		return c
	}
	if c.basis == relation.ReasonUnresolvedTarget || u.argumentsUnread(i) || u.obscures(c.target) {
		return callReference{target: c.target, args: c.args, basis: relation.ReasonParseRecovery, through: -1}
	}
	return c
}
