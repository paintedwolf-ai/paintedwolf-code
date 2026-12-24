// Package storedrecords holds the invariants over how stored records change.
package storedrecords

import (
	"maps"
	"slices"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// Family is the stored-record rule table.
var Family = invariants.Family{Name: "stored-records", Invariants: []invariants.Invariant{
	{Name: "what-is-written-back-was-read-in-its-transaction", Anchors: []invariants.Anchor{invariants.Decl("internal/db", "Queries.WithTx")}, Check: writtenBackWasReadInItsTransaction},
}}

// A record that is read, changed and written back is read in the transaction
// that writes it. Otherwise the write puts back what another transaction
// changed in between. The rule reads the generated queries and the statements
// written in code alike, and follows the values a statement sets back through
// assignments, calls and record parameters to the statement that read them. A
// statement whose condition compares a column it sets refuses a changed row by
// itself, if the code reads how many rows it changed. A rewrite whose text
// exists only at run time is refused, because nothing can judge it.
func writtenBackWasReadInItsTransaction(r *invariants.Run) {
	found, writes := scan(r)
	r.Expect(writes, "statements that change a stored row")
	for _, key := range slices.Sorted(maps.Keys(found)) {
		if !r.Exempt(key) {
			r.Report("%s", found[key])
		}
	}
}
