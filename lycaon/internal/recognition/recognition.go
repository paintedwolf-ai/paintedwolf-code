// Package recognition decides which declarations and calls of a file with a
// syntax error count. Recovery can assemble either from unrelated text. The
// notes, the outline and the source graph all ask here.
package recognition

import "iter"

// Fault says how a node came out of recovery.
type Fault uint8

const (
	Whole   Fault = iota
	Error         // text that the parser could not place
	Missing       // a token that the parser added
)

// Tree is a parsed file. Children include tokens without a name.
type Tree[N comparable] interface {
	Parent(n N) (N, bool)
	Children(n N) iter.Seq[N]
	Fault(n N) Fault
	Span(n N) (start, end int)
}

// Inside reports a node that is a fault or stands in one.
func Inside[N comparable](t Tree[N], n N) bool {
	for ok := true; ok; n, ok = t.Parent(n) {
		if t.Fault(n) != Whole {
			return true
		}
	}
	return false
}

// Call reports whether a call counts. It and its name must stand outside every
// fault, and no error may separate them. An error in its receiver or arguments
// leaves it a call. A computed callee has no name; the call stands for it.
func Call[N comparable](t Tree[N], call, name N) bool {
	if Inside(t, call) || holdsError(t, call) {
		return false
	}
	if name == call {
		return true
	}
	parent, ok := t.Parent(name)
	return !Inside(t, name) && (!ok || !holdsError(t, parent))
}

func holdsError[N comparable](t Tree[N], n N) bool {
	for child := range t.Children(n) {
		if t.Fault(child) == Error {
			return true
		}
	}
	return false
}

// Definition reports whether a declaration counts. Its name must stand outside
// every fault and its header must be whole: all up to its body, or up to the
// end of its name when it has none. An error in its body takes away only what
// it holds. A declaration without a name stands for its own name.
func Definition[N comparable](t Tree[N], definition, name N, body *N) bool {
	if Inside(t, name) || Inside(t, definition) {
		return false
	}
	_, end := t.Span(name)
	if body != nil {
		end, _ = t.Span(*body)
	}
	return !headerBroken(t, definition, body, end)
}

func headerBroken[N comparable](t Tree[N], n N, body *N, end int) bool {
	for child := range t.Children(n) {
		if body != nil && child == *body {
			continue
		}
		start, _ := t.Span(child)
		if start > end {
			continue
		}
		// A missing token has no width, so one directly before the body
		// starts where the header ends.
		fault := t.Fault(child)
		if fault != Whole && (start < end || body != nil && fault == Missing) || headerBroken(t, child, body, end) {
			return true
		}
	}
	return false
}
