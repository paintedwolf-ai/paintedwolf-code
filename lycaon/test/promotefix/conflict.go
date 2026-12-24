// Package promotefix holds shared promotion test fixtures.
package promotefix

import "strings"

// ConflictingBodies returns texts whose two sides end differently.
func ConflictingBodies() (base, primary, branch string) {
	base = strings.Repeat("line\n", 50)
	return base, strings.Repeat("line\n", 55), base + "trap\n"
}
