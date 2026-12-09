package detect

import (
	"unsafe"

	"github.com/zricethezav/gitleaks/v8/detect/budget"
)

// presentKeywords reports, by prefilter pattern number, which keywords occur
// in normalized text. It records presence, never occurrences, and its work is
// one pass over the text plus one unit per trie match whatever the keyword
// count, so metered and unmetered detection share it.
func (d *Detector) presentKeywords(normalized string, meter *budget.Meter) []bool {
	meter.Work(int64(len(normalized)))
	meter.Allocate(int64(d.prefilterSize))
	present := make([]bool, d.prefilterSize)
	// Walk only reads its input, so it may view the string's bytes.
	d.prefilter.Walk(unsafe.Slice(unsafe.StringData(normalized), len(normalized)), func(_, _, pattern int64) bool {
		meter.Work(1)
		present[pattern] = true
		return true
	})
	return present
}
