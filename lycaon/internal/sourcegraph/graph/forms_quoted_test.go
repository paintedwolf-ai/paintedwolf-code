package graph

import "testing"

func TestUnitQuotedTracksQuotationDepth(t *testing.T) {
	type step struct {
		kind string
		head string // optional head symbol name for list/list_lit/call
	}

	build := func(steps []step) (*unit, int) {
		u := &unit{
			nodes: []Node{{Kind: "source", Parent: -1}},
			first: []int{0},
			next:  []int{0},
		}
		parent := 0
		for _, s := range steps {
			idx := len(u.nodes)
			u.nodes = append(u.nodes, Node{Kind: s.kind, Parent: parent})
			u.first = append(u.first, 0)
			u.next = append(u.next, 0)
			if s.head != "" {
				start := len(u.text)
				u.text += s.head + " "
				headIdx := len(u.nodes)
				u.nodes = append(u.nodes, Node{Kind: "symbol", Parent: idx, Start: start, End: start + len(s.head)})
				u.first = append(u.first, 0)
				u.next = append(u.next, 0)
				u.first[idx] = headIdx
			}
			parent = idx
		}
		leaf := len(u.nodes)
		u.nodes = append(u.nodes, Node{Kind: "list", Parent: parent})
		u.first = append(u.first, 0)
		u.next = append(u.next, 0)
		return u, leaf
	}

	cases := []struct {
		name  string
		steps []step
		want  bool
	}{
		{name: "unquoted", steps: []step{{kind: "list"}}, want: false},
		{name: "ordinary quote node", steps: []step{{kind: "quoting_lit"}}, want: true},
		{name: "ordinary quote blocks unquote", steps: []step{{kind: "quote"}, {kind: "unquote"}}, want: true},
		{name: "list quote form", steps: []step{{kind: "list", head: "quote"}}, want: true},
		{name: "empty list ancestor skipped", steps: []step{{kind: "list"}, {kind: "list", head: "quote"}}, want: true},
		{name: "syntax quote without unquote", steps: []step{{kind: "syn_quoting_lit"}}, want: true},
		{name: "syntax quote canceled by unquote", steps: []step{{kind: "syn_quoting_lit"}, {kind: "unquoting_lit"}}, want: false},
		{name: "syntax quote canceled by splice", steps: []step{{kind: "syn_quoting_lit"}, {kind: "unquote_splicing_lit"}}, want: false},
		{name: "nested syntax quote depth 2 minus 1", steps: []step{{kind: "syn_quoting_lit"}, {kind: "syn_quoting_lit"}, {kind: "unquoting_lit"}}, want: true},
		{name: "nested syntax quote depth 2 minus 2", steps: []step{{kind: "syn_quoting_lit"}, {kind: "syn_quoting_lit"}, {kind: "unquoting_lit"}, {kind: "unquoting_lit"}}, want: false},
		{name: "list quasiquote canceled by list unquote", steps: []step{{kind: "list", head: "quasiquote"}, {kind: "list", head: "unquote"}}, want: false},
		{name: "list quasiquote canceled by list splice", steps: []step{{kind: "list", head: "quasiquote"}, {kind: "list", head: "unquote-splicing"}}, want: false},
		{name: "quote inside quasiquote still allows unquote", steps: []step{{kind: "quasiquote"}, {kind: "quote"}, {kind: "unquote"}}, want: false},
		{name: "quote inside unquote stays inert", steps: []step{{kind: "quasiquote"}, {kind: "unquote"}, {kind: "quote"}}, want: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u, leaf := build(tc.steps)
			if got := forms(u).quoted(leaf); got != tc.want {
				t.Fatalf("quoted() = %v, want %v", got, tc.want)
			}
		})
	}
}
