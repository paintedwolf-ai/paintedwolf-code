package callform

import "iter"

// Damage is what a syntax error did to one node. The shared analysis finds it.
type Damage uint8

const (
	// Lost is a node that the parser could not place or that it added. What
	// stands inside such a node can still be whole.
	Lost Damage = 1 << iota
	// Split is a node whose parts do not belong together for certain: an error
	// stands directly in it, or a part of it is missing. A missing last token,
	// such as a closing bracket, splits nothing.
	Split
	// Header is a declaration with a fault before its body. Its name and
	// parameters are uncertain.
	Header
)

// Counts reports whether a call counts in a file with a syntax error. It takes
// the damage of every node from the name of the callee up to the call. A
// computed callee has no name, so there the call stands alone. Damage to a
// receiver, to an argument or around the call is not on that way.
func Counts(way iter.Seq[Damage]) bool {
	for damage := range way {
		if damage&(Lost|Split) != 0 {
			return false
		}
	}
	return true
}
