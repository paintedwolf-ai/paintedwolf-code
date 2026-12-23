package docedit

import "slices"

const fresh = -1

// maxAlignment bounds the table that aligns two element lists.
const maxAlignment = 1 << 22

// plan says, for each child of now, which child of was it continues.
type plan []int

func (p plan) kept() []int {
	kept := make([]int, 0, len(p))
	for _, i := range p {
		if i != fresh {
			kept = append(kept, i)
		}
	}
	return kept
}

// inOrder reports whether the kept children stand in their source order.
func (p plan) inOrder() bool { return slices.IsSorted(p.kept()) }

// planMembers continues members by key; a member under a new key continues the
// source member its value came from, which is a renamed key.
func planMembers(was, now *Value) plan {
	at := make(map[string]int, len(was.Members))
	for i, m := range was.Members {
		at[m.Key] = i
	}
	p := make(plan, len(now.Members))
	used := make([]bool, len(was.Members))
	for j, m := range now.Members {
		p[j] = fresh
		if i, ok := at[m.Key]; ok {
			p[j], used[i] = i, true
		}
	}
	origins := originIndex(was)
	for j, m := range now.Members {
		if i, ok := origins[m.Value.Origin]; ok && p[j] == fresh && !used[i] {
			p[j], used[i] = i, true
		}
	}
	return p
}

func originIndex(v *Value) map[int]int {
	index := make(map[int]int, v.size())
	for i := range v.size() {
		if id := v.child(i).Value.Origin; id != 0 {
			index[id] = i
		}
	}
	return index
}

// matching pairs the elements of two lists step by step.
type matching struct {
	was, now   []*Value
	plan       plan
	used       []bool
	wasP, nowP []uint64
}

func (m *matching) pair(i, j int) { m.plan[j], m.used[i] = i, true }

func (m *matching) open() (was, now []int) {
	for i := range m.was {
		if !m.used[i] {
			was = append(was, i)
		}
	}
	for j := range m.now {
		if m.plan[j] == fresh {
			now = append(now, j)
		}
	}
	return was, now
}

// planElements continues elements by where they came from, then by equality,
// then by likeness. text tells apart equal elements written differently; when
// the result does not say which of two such elements left, ok is false.
func planElements(was, now *Value, text func(int) string) (p plan, ok bool) {
	return planItems(was, now, func(i, j int) bool { return text(i) == text(j) })
}

// ambiguous names the refusal of a result that does not say which of two
// equal elements left.
const ambiguous = "choice between equal elements"

func planItems(was, now *Value, alike func(i, j int) bool) (p plan, ok bool) {
	m := &matching{was: was.Items, now: now.Items, plan: make(plan, len(now.Items)), used: make([]bool, len(was.Items))}
	origins, traced := originIndex(was), false
	for j, v := range m.now {
		m.plan[j] = fresh
		if i, found := origins[v.Origin]; found && !m.used[i] {
			m.pair(i, j)
			traced = true
		}
	}
	for _, v := range m.was {
		m.wasP = append(m.wasP, fingerprint(v))
	}
	for _, v := range m.now {
		m.nowP = append(m.nowP, fingerprint(v))
	}
	if len(m.was) == len(m.now) {
		m.pairInPlace()
	} else {
		m.pairInSequence()
	}
	m.pairMoved()
	m.pairAlike()
	return m.plan, traced || m.unambiguous(alike)
}

func (m *matching) equal(i, j int) bool {
	return m.wasP[i] == m.nowP[j] && same(m.was[i], m.now[j])
}

func (m *matching) pairInPlace() {
	for i := range m.was {
		if !m.used[i] && m.plan[i] == fresh && m.equal(i, i) {
			m.pair(i, i)
		}
	}
}

// pairInSequence keeps the longest run of equal elements in order.
func (m *matching) pairInSequence() {
	was, now := m.open()
	for len(was) > 0 && len(now) > 0 && m.equal(was[0], now[0]) {
		m.pair(was[0], now[0])
		was, now = was[1:], now[1:]
	}
	for len(was) > 0 && len(now) > 0 && m.equal(was[len(was)-1], now[len(now)-1]) {
		m.pair(was[len(was)-1], now[len(now)-1])
		was, now = was[:len(was)-1], now[:len(now)-1]
	}
	if len(was) == 0 || len(now) == 0 || len(was) > maxAlignment/len(now) {
		return
	}
	width := len(now) + 1
	longest := make([]int32, (len(was)+1)*width)
	for a := len(was) - 1; a >= 0; a-- {
		for b := len(now) - 1; b >= 0; b-- {
			if m.wasP[was[a]] == m.nowP[now[b]] {
				longest[a*width+b] = longest[(a+1)*width+b+1] + 1
			} else {
				longest[a*width+b] = max(longest[(a+1)*width+b], longest[a*width+b+1])
			}
		}
	}
	for a, b := 0, 0; a < len(was) && b < len(now); {
		switch {
		case m.equal(was[a], now[b]):
			m.pair(was[a], now[b])
			a, b = a+1, b+1
		case longest[(a+1)*width+b] >= longest[a*width+b+1]:
			a++
		default:
			b++
		}
	}
}

// pairMoved continues elements that are equal to one elsewhere in the source.
func (m *matching) pairMoved() {
	was, now := m.open()
	at := make(map[uint64][]int, len(was))
	for _, i := range was {
		at[m.wasP[i]] = append(at[m.wasP[i]], i)
	}
	for _, j := range now {
		if left := at[m.nowP[j]]; len(left) > 0 && m.equal(left[0], j) {
			m.pair(left[0], j)
			at[m.nowP[j]] = left[1:]
		}
	}
}

// pairAlike continues changed elements: one for one when as many are open on
// both sides, else the likest one that keeps the order.
func (m *matching) pairAlike() {
	was, now := m.open()
	if len(was) == len(now) {
		for k := range was {
			m.pair(was[k], now[k])
		}
		return
	}
	if len(was) > 0 && len(now) > maxAlignment/len(was) {
		return
	}
	for _, j := range now {
		best, score := fresh, 0
		for _, i := range was {
			if s := likeness(m.was[i], m.now[j]); !m.used[i] && s > score && m.keepsOrder(i, j) {
				best, score = i, s
			}
		}
		if best != fresh {
			m.pair(best, j)
		}
	}
}

func (m *matching) keepsOrder(i, j int) bool {
	for k, src := range m.plan {
		if src != fresh && (k < j) != (src < i) {
			return false
		}
	}
	return true
}

// likeness counts the members two mappings share.
func likeness(a, b *Value) int {
	if a.Kind != Mapping || b.Kind != Mapping {
		return 0
	}
	shared := 0
	for _, m := range b.Members {
		if v, ok := a.Member(m.Key); ok && same(v, m.Value) {
			shared++
		}
	}
	return shared
}

// unambiguous reports whether no removed element could stand in for an equal
// neighbour that stayed and is written differently.
func (m *matching) unambiguous(alike func(i, j int) bool) bool {
	for gone := range m.was {
		if m.used[gone] {
			continue
		}
		for _, step := range []int{-1, 1} {
			for i := gone + step; i >= 0 && i < len(m.was); i += step {
				if m.wasP[i] == m.wasP[gone] && m.used[i] && !alike(i, gone) {
					return false
				}
				if m.used[i] {
					break
				}
			}
		}
	}
	return true
}
