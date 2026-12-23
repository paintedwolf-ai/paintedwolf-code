package overlayplan

import (
	"cmp"
	"slices"
)

// constraints is what must land before what.
type constraints map[string]map[string]bool

func (c constraints) add(before, after string) {
	if before == after {
		return
	}
	if c[after] == nil {
		c[after] = map[string]bool{}
	}
	c[after][before] = true
}

// place orders the plannable entries and records each one's position. A result
// whose ancestry was refused, or that is left in or behind a cycle, takes no
// position; cycle members name each other in BlockedBy, and a result behind a
// cycle names what holds it in After.
func place(entries []Entry, parents map[string][]string, shared []SharedPath) []string {
	open := map[string]*Entry{}
	for i := range entries {
		if e := &entries[i]; !e.unfinished && e.Refusal == "" {
			open[e.Handle] = e
		}
	}
	hard, preferred := constraints{}, constraints{}
	for handle, e := range open {
		for _, parent := range parents[handle] {
			if open[parent] != nil {
				hard.add(parent, handle)
			}
		}
		for _, after := range e.After {
			if open[after] != nil {
				preferred.add(after, handle)
			}
		}
		for _, sibling := range e.BlockedBy {
			if open[sibling] != nil {
				preferred.add(handle, sibling)
			}
		}
	}
	// Two results that each land cleanly only first are a choice, not an
	// order: either may land, so the pair constrains nothing. The result with
	// the fewest such rivals goes first and leaves the most landing cleanly.
	rivals := map[string]int{}
	for after, befores := range preferred {
		for before := range befores {
			if preferred[before][after] {
				rivals[after]++
				continue
			}
			hard.add(before, after)
		}
	}
	overlap := map[string]int{}
	for _, row := range shared {
		for _, handle := range row.Handles {
			overlap[handle]++
		}
	}
	first := func(a, b string) int {
		return cmp.Or(cmp.Compare(rivals[a], rivals[b]), cmp.Compare(overlap[a], overlap[b]), cmp.Compare(a, b))
	}

	var sequence []string
	for len(open) > 0 {
		var ready []string
		for handle := range open {
			if len(hard[handle]) == 0 {
				ready = append(ready, handle)
			}
		}
		if len(ready) == 0 {
			break
		}
		next := slices.MinFunc(ready, first)
		sequence = append(sequence, next)
		open[next].Position = len(sequence)
		delete(open, next)
		for _, befores := range hard {
			delete(befores, next)
		}
	}
	for handle, e := range open {
		var others []string
		for other := range open {
			if other != handle && hard.reaches(handle, other) && hard.reaches(other, handle) {
				others = append(others, other)
			}
		}
		slices.Sort(others)
		e.BlockedBy = appendMissing(e.BlockedBy, others, handle)
		// What holds a result behind the cycle must land before it.
		var holders []string
		for before := range hard[handle] {
			if !slices.Contains(others, before) {
				holders = append(holders, before)
			}
		}
		slices.Sort(holders)
		e.After = appendMissing(e.After, holders, handle)
	}
	return sequence
}

// reaches reports whether to must land, directly or through others, before from.
func (c constraints) reaches(from, to string) bool {
	seen := map[string]bool{from: true}
	queue := []string{from}
	for len(queue) > 0 {
		at := queue[0]
		queue = queue[1:]
		for before := range c[at] {
			if before == to {
				return true
			}
			if !seen[before] {
				seen[before] = true
				queue = append(queue, before)
			}
		}
	}
	return false
}
