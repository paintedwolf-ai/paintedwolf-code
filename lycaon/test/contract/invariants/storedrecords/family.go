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
	{Name: "a-scan-schedule-row-is-stored-with-its-due-time", Anchors: scheduleAnchors(), Check: scanScheduleRowIsStoredWithItsDueTime},
}}

const (
	scanDir     = "internal/scan"
	scheduleDir = "internal/scan/cadence"
	// scheduleFixtures give a test the stored rows it starts from.
	scheduleFixtures = "internal/scan/scantest"
)

// scheduleDoors names, for each store method that writes scan schedule rows, the
// one function that calls it.
var scheduleDoors = []struct{ store, method, door string }{
	{"SeriesStore", "ChangeSeries", "seriesPlanner.storeLocked"},
	{"FullPassStore", "RecordFullPass", "fullPassAdmission.recordLocked"},
}

func scheduleAnchors() []invariants.Anchor {
	anchors := make([]invariants.Anchor, 0, 2*len(scheduleDoors))
	for _, w := range scheduleDoors {
		anchors = append(anchors, invariants.Func(scheduleDir, w.door), invariants.Func(scanDir, w.store+"."+w.method))
	}
	return anchors
}

// A door makes a scanner with work due before its row is stored. A row stored
// past it can owe a scan that nothing ever starts.
func scanScheduleRowIsStoredWithItsDueTime(r *invariants.Run) {
	for _, w := range scheduleDoors {
		inside := 0
		for _, f := range r.GoFiles(invariants.Production, invariants.Source...) {
			if f.Dir == scheduleFixtures {
				continue
			}
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				if fn := f.EnclosingFunc(ref.Pos); f.Dir == scheduleDir && fn != nil && invariants.FuncName(fn) == w.door {
					inside++
					return
				}
				r.ReportAt(ref.Pos, "store a scan schedule row through %s, which gives waiting work its due time", w.door)
			}, invariants.Identity{Pkg: module + "/" + scanDir, Recv: w.store, Name: w.method})
		}
		r.Expect(inside, w.store+"."+w.method+" calls inside "+w.door)
	}
}

// A record that is read, changed and written back is read in the transaction
// that writes it. Otherwise the write puts back what another transaction
// changed in between. The rule follows the values a query sets back through
// assignments, calls and record parameters to the query that read them. A query
// whose condition compares a column it sets refuses a changed row by itself.
func writtenBackWasReadInItsTransaction(r *invariants.Run) {
	found, writes := scan(r)
	r.Expect(writes, "queries that change a stored row")
	for _, key := range slices.Sorted(maps.Keys(found)) {
		if !r.Exempt(key) {
			r.Report("%s", found[key])
		}
	}
}
