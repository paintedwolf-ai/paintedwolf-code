package graph

import (
	"cmp"
	"slices"
	"strings"
)

type seed struct {
	role  string
	index int
}
type seedSet struct {
	enclosing binding
	items     []seed
}

// Collect each declaration's expressions in syntax order. Nested calls and
// returns are distinct roles, even when their byte ranges intersect.
func seeds(a *analysis) map[string]*seedSet {
	values := map[string]*seedSet{}
	for _, d := range a.docs {
		for _, b := range d.definitions {
			values[b.id()] = &seedSet{enclosing: b}
		}
		add := func(enclosing, i int, role string) {
			if i <= 0 {
				return
			}
			dest := values[d.ids[enclosing]]
			if dest != nil {
				dest.items = append(dest.items, seed{role, i})
			}
		}
		for enclosing, list := range d.returns {
			for _, v := range list {
				add(enclosing, v, "return")
			}
		}
		for i, n := range d.unit.nodes {
			enclosing := d.owner[i]
			switch {
			case assignment(n.Kind):
				add(enclosing, d.unit.field(i, "right", "value"), "write")
			case has("if_statement if_expression conditional_expression while_statement", n.Kind):
				add(enclosing, d.unit.field(i, "condition", "predicate"), "condition")
			case d.callSite(i):
				for _, arg := range d.unit.args(i) {
					add(enclosing, arg, "input")
				}
			}
		}
	}
	return values
}

type occurrence struct{ role, kind, text string }

func (s *seedSet) key(v seed) occurrence {
	d := s.enclosing.doc
	return occurrence{v.role, d.unit.nodes[v.index].Kind, d.unit.raw(v.index)}
}
func (s *seedSet) counts() map[occurrence]int {
	counts := map[occurrence]int{}
	if s != nil {
		for _, v := range s.items {
			counts[s.key(v)]++
		}
	}
	return counts
}

// Compare every non-value byte between selected expressions, including call
// target, write destination, punctuation and intervening side effects. A
// candidate with unmatched syntax still has useful live seeds but no proof
// of complete attribution.
func (s *seedSet) skeleton() string {
	d := s.enclosing.doc
	enclosing := d.unit.nodes[s.enclosing.index]
	offset := enclosing.Start
	var b strings.Builder
	slices.SortFunc(s.items, func(a, b seed) int { return cmp.Compare(a.index, b.index) })
	for _, v := range s.items {
		n := d.unit.nodes[v.index]
		if n.Start < offset || n.End > enclosing.End {
			continue
		}
		b.WriteString(d.unit.text[offset:n.Start])
		b.WriteByte(0)
		b.WriteString(v.role)
		b.WriteByte(0)
		offset = n.End
	}
	b.WriteString(d.unit.text[offset:enclosing.End])
	return b.String()
}

func seedChanges(out rows, old, current *analysis) bool {
	before, after := seeds(old), seeds(current)
	complete := true
	for _, c := range out["changes"] {
		if c[changeKind] == "moved" || c[changeKind] == "renamed" {
			continue
		}
		if c[changeKind] == "uncertain" {
			complete = false
			continue
		}
		base, _ := c[changeBefore].(string)
		live, _ := c[changeAfter].(string)
		left, right := before[base], after[live]
		if right == nil {
			complete = false
			out.add("diagnostics", "no_live_value", "comparison", "changed_values", nil, c[changeOldPath], c[changeOldLine], nil, nil, nil, int64(1))
			continue
		}
		if c[changeKind] == "modified" && left != nil {
			if span, ok := commentEdit(left.enclosing, right.enclosing); ok {
				out.add("diagnostics", "documentation_only", "comparison", "changes", right.enclosing.doc.unit.file.Lang, c[changePath], int64(span.Line), int64(span.Column), c[changeID], "Only existing line-comment prose changed within the compared span", int64(1))
				continue
			}
		}
		previous, next := left.counts(), right.counts()
		mapped := left != nil && len(left.items) == len(right.items) && left.skeleton() == right.skeleton()
		published := 0
		for index, v := range right.items {
			key := right.key(v)
			if previous[key] != 0 {
				// A shifted or duplicated old value has no uniquely new
				// occurrence. Never seed it just because its ordinal moved.
				if next[key] != previous[key] || index >= len(left.items) || left.key(left.items[index]) != key {
					mapped = false
				}
				continue
			}
			if next[key] > 1 && left != nil {
				mapped = false
			}
			out.add("changed_values", c[changeID], right.enclosing.doc.ids[v.index], v.role)
			published++
		}
		if !mapped || published == 0 {
			complete = false
			out.add("diagnostics", "unmapped_edit", "comparison", "changed_values", nil, c[changePath], c[changeLine], nil, live, nil, int64(1))
		}
	}
	return complete
}
