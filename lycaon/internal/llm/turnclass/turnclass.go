// Package turnclass declares the request-control classes of completion turns.
package turnclass

// Class groups completion requests for request-control policy.
type Class string

const (
	// Orchestration covers tool-heavy dispatch, investigate, promote, and worker turns.
	Orchestration Class = "orchestration"
	// Open covers synthesis, routing, and other user-facing prose turns.
	Open Class = "open"
)

// All lists every class.
func All() []Class {
	return []Class{Orchestration, Open}
}

// Valid reports whether c is a declared class.
func Valid(c Class) bool {
	for _, known := range All() {
		if c == known {
			return true
		}
	}
	return false
}
