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

// withholdOnBases leaves without a place every result that builds, directly or
// through others, on one that has none, and names those bases.
func withholdOnBases(entries []Entry, bases map[string][]string) {
	held := map[string]bool{}
	for _, e := range entries {
		held[e.Handle] = e.Reason != ""
	}
	for again := true; again; {
		again = false
		for i := range entries {
			e := &entries[i]
			if e.Reason != "" || !slices.ContainsFunc(bases[e.Handle], func(base string) bool { return held[base] }) {
				continue
			}
			e.Reason, held[e.Handle], again = ReasonBaseNotPlaced, true, true
		}
	}
	for i := range entries {
		if e := &entries[i]; e.Reason == ReasonBaseNotPlaced {
			for _, base := range bases[e.Handle] {
				if held[base] {
					e.BlockedBy = append(e.BlockedBy, base)
				}
			}
		}
	}
}

// place orders the entries that have no reason against them and records each
// one's position.
func place(entries []Entry, bases map[string][]string, shared []SharedPath) []string {
	open := map[string]*Entry{}
	for i := range entries {
		if e := &entries[i]; e.Reason == "" {
			open[e.Handle] = e
		}
	}
	stacked, order := constraints{}, constraints{}
	for handle, e := range open {
		for _, base := range bases[handle] {
			if open[base] != nil {
				stacked.add(base, handle)
				order.add(base, handle)
			}
		}
		for _, after := range e.After {
			if open[after] != nil {
				order.add(after, handle)
			}
		}
		for _, before := range e.Before {
			if open[before] != nil {
				order.add(handle, before)
			}
		}
	}
	// Results that each land cleanly only before the other are a choice, not an
	// order: any may land first, so judgements around such a loop constrain
	// nothing. The result in the fewest goes first and leaves the most landing
	// cleanly.
	rivals := order.dropLoops(func(before, after string) bool { return stacked[after][before] })
	order.dropLoops(func(string, string) bool { return false })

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
			if len(order[handle]) == 0 {
				ready = append(ready, handle)
			}
		}
		next := slices.MinFunc(ready, first)
		sequence = append(sequence, next)
		open[next].Position = len(sequence)
		delete(open, next)
		for _, befores := range order {
			delete(befores, next)
		}
	}
	return sequence
}

// dropLoops removes every constraint that is part of a loop, except those keep
// holds on to, and counts how many it removed from each result.
func (c constraints) dropLoops(keep func(before, after string) bool) map[string]int {
	type edge struct{ before, after string }
	var loops []edge
	for after, befores := range c {
		for before := range befores {
			if c.reaches(before, after) && !keep(before, after) {
				loops = append(loops, edge{before, after})
			}
		}
	}
	dropped := map[string]int{}
	for _, e := range loops {
		delete(c[e.after], e.before)
		dropped[e.after]++
	}
	return dropped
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
