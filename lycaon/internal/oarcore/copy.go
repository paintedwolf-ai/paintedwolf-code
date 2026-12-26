package oarcore

// Copy-binding language ([OAR-COPY-1]–).
// Parses at load and substitutes after the decision.

import (
	"strconv"
	"strings"
)

// copyLoadError is a copy member the binding grammar cannot derive. Its
// message is the single machine token a fixture matches on.
type copyLoadError struct{ Token string }

func (e *copyLoadError) Error() string { return e.Token }

func copyLoadErr(token string) error {
	return &copyLoadError{Token: token}
}

// CopyBinding is one fact a copy member names.
type CopyBinding struct {
	Name        string
	Interpolate bool
}

// ByteSpan is a byte range [Start, End) within a rendered string.
type ByteSpan struct {
	Start int
	End   int
}

// EmittedBinding records one interpolated binding and its exact byte span
// [Start, End) within the rendered copy string. For slice values, Elements
// records the exact byte span of each formatted element.
type EmittedBinding struct {
	Name     string
	Start    int
	End      int
	Elements []ByteSpan
}

type copyNodeKind int

const (
	copyText copyNodeKind = iota
	copyBind
	copyIf
)

type copyNode struct {
	kind   copyNodeKind
	value  string
	name   string
	negate bool
	then   []copyNode
	elseN  []copyNode
}

func copyInterpolatable(t FactType) bool {
	switch t {
	case TypeString, TypeBool, TypeInt, TypeDouble, TypeListString:
		return true
	case TypeListMap, TypeMap:
	}
	return false
}

func copyIsWS(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

func copySkipWS(s string, i int) int {
	for i < len(s) && copyIsWS(s[i]) {
		i++
	}
	return i
}

func copyIsLetter(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

func copyReadIdent(s string, i int) (name string, next int, ok bool) {
	i = copySkipWS(s, i)
	if i >= len(s) {
		return "", i, false
	}
	start := i
	c := s[i]
	if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_') {
		return "", i, false
	}
	i++
	for i < len(s) {
		c = s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '.' {
			i++
			continue
		}
		break
	}
	name = s[start:i]
	if !factNameRE.MatchString(name) {
		return "", i, false
	}
	return name, copySkipWS(s, i), true
}

func copyParseTag(s string, i int, open string) (body string, next int, err error) {
	close := "}}"
	token := "binding"
	if open == "{%" {
		close = "%}"
		token = "conditional"
	}
	if i < 0 || i+len(open) > len(s) {
		return "", 0, copyLoadErr("endif")
	}
	end := strings.Index(s[i+len(open):], close)
	if end < 0 {
		return "", 0, copyLoadErr(token)
	}
	end += i + len(open)
	return s[i+len(open) : end], end + len(close), nil
}

func copyReadWord(s string, i int) (word string, next int) {
	start := i
	for i < len(s) && copyIsLetter(s[i]) {
		i++
	}
	return s[start:i], copySkipWS(s, i)
}

func copyParseNodes(s string, from int, until map[string]bool) (nodes []copyNode, next int, err error) {
	i := from
	for i < len(s) {
		bindAt := strings.Index(s[i:], "{{")
		tagAt := strings.Index(s[i:], "{%")
		open := "{{"
		at := -1
		if bindAt >= 0 && (tagAt < 0 || bindAt <= tagAt) {
			at = i + bindAt
			open = "{{"
		} else if tagAt >= 0 {
			at = i + tagAt
			open = "{%"
		}
		if at < 0 {
			if i < len(s) {
				nodes = append(nodes, copyNode{kind: copyText, value: s[i:]})
			}
			return nodes, len(s), nil
		}
		if at > i {
			nodes = append(nodes, copyNode{kind: copyText, value: s[i:at]})
		}
		body, after, err := copyParseTag(s, at, open)
		if err != nil {
			return nil, 0, err
		}
		if open == "{{" {
			name, identNext, ok := copyReadIdent(body, 0)
			if !ok || identNext != len(body) {
				return nil, 0, copyLoadErr("binding")
			}
			nodes = append(nodes, copyNode{kind: copyBind, name: name})
			i = after
			continue
		}
		p := copySkipWS(body, 0)
		word, p := copyReadWord(body, p)
		if until[word] && p == len(body) {
			return nodes, at, nil
		}
		if word == "if" {
			negate := false
			if strings.HasPrefix(body[p:], "not") && (p+3 == len(body) || copyIsWS(body[p+3])) {
				negate = true
				p = copySkipWS(body, p+3)
			}
			name, identNext, ok := copyReadIdent(body, p)
			if !ok || identNext != len(body) {
				return nil, 0, copyLoadErr("if")
			}
			thenNodes, thenAt, err := copyParseNodes(s, after, map[string]bool{"else": true, "endif": true})
			if err != nil {
				return nil, 0, err
			}
			closerBody, closerNext, err := copyParseTag(s, thenAt, "{%")
			if err != nil {
				return nil, 0, err
			}
			q := copySkipWS(closerBody, 0)
			closerWord, q := copyReadWord(closerBody, q)
			if q != len(closerBody) {
				if closerWord == "" {
					closerWord = "conditional"
				}
				return nil, 0, copyLoadErr(closerWord)
			}
			var elseNodes []copyNode
			var done int
			switch closerWord {
			case "else":
				elsePart, elseAt, err := copyParseNodes(s, closerNext, map[string]bool{"endif": true})
				if err != nil {
					return nil, 0, err
				}
				elseNodes = elsePart
				endBody, endNext, err := copyParseTag(s, elseAt, "{%")
				if err != nil {
					return nil, 0, err
				}
				e := copySkipWS(endBody, 0)
				endWord, e := copyReadWord(endBody, e)
				if endWord != "endif" || e != len(endBody) {
					if endWord == "" {
						endWord = "endif"
					}
					return nil, 0, copyLoadErr(endWord)
				}
				done = endNext
			case "endif":
				done = closerNext
			default:
				if closerWord == "" {
					closerWord = "conditional"
				}
				return nil, 0, copyLoadErr(closerWord)
			}
			nodes = append(nodes, copyNode{kind: copyIf, name: name, negate: negate, then: thenNodes, elseN: elseNodes})
			i = done
			continue
		}
		if word == "" {
			word = "conditional"
		}
		return nil, 0, copyLoadErr(word)
	}
	return nodes, i, nil
}

func walkCopy(nodes []copyNode, visit func(copyNode)) {
	for _, n := range nodes {
		visit(n)
		if n.kind == copyIf {
			walkCopy(n.then, visit)
			walkCopy(n.elseN, visit)
		}
	}
}

func parseCopySource(source string) ([]copyNode, error) {
	nodes, next, err := copyParseNodes(source, 0, map[string]bool{})
	if err != nil {
		return nil, err
	}
	if next != len(source) && strings.Contains(source[next:], "{%") {
		return nil, copyLoadErr("conditional")
	}
	return nodes, nil
}

// CopyBranches counts where a copy member shows a binding relative to a guard
// value: inside a branch that renders only when the guard is set, only when it
// is empty, or regardless of it.
type CopyBranches struct {
	WhenSet   int
	WhenEmpty int
	Either    int
}

// CountCopyBranches locates every binding a copy member shows relative to
// {% if guard %} branches, keyed by binding name.
func CountCopyBranches(source, guard string) (map[string]CopyBranches, error) {
	nodes, err := parseCopySource(source)
	if err != nil {
		return nil, err
	}
	out := map[string]CopyBranches{}
	countCopyBranches(nodes, guard, 0, out)
	return out, nil
}

// state is 0 outside any guard branch, 1 under a set branch, -1 under an empty
// one. The outermost guard branch decides; a nested contradiction is dead copy.
func countCopyBranches(nodes []copyNode, guard string, state int, out map[string]CopyBranches) {
	for _, n := range nodes {
		switch n.kind {
		case copyBind:
			counts := out[n.name]
			switch state {
			case 1:
				counts.WhenSet++
			case -1:
				counts.WhenEmpty++
			default:
				counts.Either++
			}
			out[n.name] = counts
		case copyIf:
			thenState, elseState := state, state
			if state == 0 && n.name == guard {
				thenState, elseState = 1, -1
				if n.negate {
					thenState, elseState = -1, 1
				}
			}
			countCopyBranches(n.then, guard, thenState, out)
			countCopyBranches(n.elseN, guard, elseState, out)
		case copyText:
		}
	}
}

// ParseCopy returns each fact referenced by a copy member.
func ParseCopy(source string) ([]CopyBinding, error) {
	nodes, err := parseCopySource(source)
	if err != nil {
		return nil, err
	}
	out := make([]CopyBinding, 0)
	seen := map[string]bool{}
	walkCopy(nodes, func(n copyNode) {
		switch n.kind {
		case copyBind:
			key := "bind:" + n.name
			if !seen[key] {
				seen[key] = true
				out = append(out, CopyBinding{Name: n.name, Interpolate: true})
			}
		case copyIf:
			key := "if:" + n.name
			if !seen[key] {
				seen[key] = true
				out = append(out, CopyBinding{Name: n.name, Interpolate: false})
			}
		case copyText:
		}
	})
	return out, nil
}

// RenameCopyReferences rewrites the facts a copy source interpolates or tests.
// Source outside the copy language is returned as written.
func RenameCopyReferences(source string, rename func(string) string) string {
	if _, err := parseCopySource(source); err != nil {
		return source
	}
	var out strings.Builder
	at := 0
	for i := 0; i+1 < len(source); {
		start := -1
		switch source[i : i+2] {
		case "{{":
			start = copySkipWS(source, i+2)
		case "{%":
			if word, next := copyReadWord(source, copySkipWS(source, i+2)); word == "if" {
				start = next
				if strings.HasPrefix(source[start:], "not") && copyIsWS(source[start+3]) {
					start = copySkipWS(source, start+3)
				}
			}
		}
		i++
		if start < 0 {
			continue
		}
		if name, next, ok := copyReadIdent(source, start); ok {
			out.WriteString(source[at:start])
			out.WriteString(rename(name))
			at = start + len(name)
			i = next
		}
	}
	out.WriteString(source[at:])
	return out.String()
}

func copyIsZero(v value) bool {
	switch x := v.(type) {
	case bool:
		return !x
	case int64:
		return x == 0
	case int:
		return x == 0
	case float64:
		return x == 0
	case string:
		return x == ""
	case []string:
		return len(x) == 0
	case []map[string]any:
		return len(x) == 0
	case []any:
		return len(x) == 0
	case map[string]any:
		return len(x) == 0
	default:
		return true
	}
}

func writeCopyInterpolated(b *strings.Builder, v value, track bool) []ByteSpan {
	switch x := v.(type) {
	case string:
		b.WriteString(x)
	case bool:
		if x {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case int64:
		b.WriteString(strconv.FormatInt(x, 10))
	case int:
		b.WriteString(strconv.Itoa(x))
	case float64:
		b.WriteString(CanonicalDouble(x))
	case []string:
		return writeCopyStringSlice(b, x, track)
	case []any:
		values, err := coerce(x, TypeListString, "copy")
		if err != nil {
			return nil
		}
		return writeCopyStringSlice(b, values.([]string), track)
	}
	return nil
}

func writeCopyStringSlice(b *strings.Builder, items []string, track bool) []ByteSpan {
	var spans []ByteSpan
	if track && len(items) > 0 {
		spans = make([]ByteSpan, 0, len(items))
	}
	for i, item := range items {
		if i > 0 {
			b.WriteString(", ")
		}
		start := b.Len()
		b.WriteString(item)
		end := b.Len()
		if track {
			spans = append(spans, ByteSpan{Start: start, End: end})
		}
	}
	return spans
}

func renderCopyNodes(nodes []copyNode, lookup func(string) value, b *strings.Builder, onBind func(EmittedBinding)) {
	for _, n := range nodes {
		switch n.kind {
		case copyText:
			b.WriteString(n.value)
		case copyBind:
			start := b.Len()
			elems := writeCopyInterpolated(b, lookup(n.name), onBind != nil)
			end := b.Len()
			if onBind != nil && end > start {
				onBind(EmittedBinding{Name: n.name, Start: start, End: end, Elements: elems})
			}
		case copyIf:
			take := !copyIsZero(lookup(n.name))
			if n.negate {
				take = copyIsZero(lookup(n.name))
			}
			if take {
				renderCopyNodes(n.then, lookup, b, onBind)
			} else {
				renderCopyNodes(n.elseN, lookup, b, onBind)
			}
		}
	}
}

// renderCopy substitutes bindings in a copy member that has already passed load.
func renderCopy(source string, lookup func(string) value) string {
	return renderCopyTracked(source, lookup, nil)
}

func renderCopyTracked(source string, lookup func(string) value, onBind func(EmittedBinding)) string {
	if !strings.Contains(source, "{{") && !strings.Contains(source, "{%") {
		return source
	}
	nodes, _, err := copyParseNodes(source, 0, map[string]bool{})
	if err != nil {
		return source
	}
	var b strings.Builder
	renderCopyNodes(nodes, lookup, &b, onBind)
	return b.String()
}

// RenderCopy validates observations using the same capability as the document.
func (r *Rule) RenderCopy(facts map[string]any) (map[string]string, error) {
	out, _, err := r.renderCopyFields(facts, false)
	return out, err
}

// RenderCopyWithBindings renders every copy field and returns the bindings and
// exact byte spans actually interpolated in taken branches for each field.
func (r *Rule) RenderCopyWithBindings(facts map[string]any) (map[string]string, map[string][]EmittedBinding, error) {
	return r.renderCopyFields(facts, true)
}

func (r *Rule) renderCopyFields(facts map[string]any, trackBindings bool) (map[string]string, map[string][]EmittedBinding, error) {
	values := make(map[string]value)
	for _, source := range r.Copy {
		bindings, err := ParseCopy(source)
		if err != nil {
			return nil, nil, err
		}
		for _, binding := range bindings {
			decl := r.environment.Facts[binding.Name]
			v := zeroValue(decl.Type)
			if raw, present := facts[binding.Name]; present {
				v, err = coerce(raw, decl.Type, binding.Name)
				if err != nil {
					return nil, nil, err
				}
			}
			values[binding.Name] = v
		}
	}
	out := make(map[string]string, len(r.Copy))
	var emitted map[string][]EmittedBinding
	if trackBindings {
		emitted = make(map[string][]EmittedBinding, len(r.Copy))
	}
	for key, source := range r.Copy {
		var onBind func(EmittedBinding)
		if trackBindings {
			k := key
			onBind = func(b EmittedBinding) {
				emitted[k] = append(emitted[k], b)
			}
		}
		out[key] = renderCopyTracked(source, func(name string) value { return values[name] }, onBind)
	}
	return out, emitted, nil
}
