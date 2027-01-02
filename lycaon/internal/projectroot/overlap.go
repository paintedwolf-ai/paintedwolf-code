package projectroot

import "strings"

// PathsOverlap reports whether two paths of one folder are the same or one is a
// folder above the other, so that changing one changes the other.
func PathsOverlap(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

// DisplayOverlapping spells other, a path that overlaps rel, as display spells
// rel.
func DisplayOverlapping(display, rel, other string) string {
	if len(other) >= len(rel) {
		return display + other[len(rel):]
	}
	return strings.TrimSuffix(display, rel[len(other):])
}
