package detect

import "github.com/zricethezav/gitleaks/v8/detect/budget"

// presentKeywords reports, by prefilter pattern number, which keywords occur
// in normalized text. It records presence, never occurrences, and its work is
// one pass over the text plus one unit per trie match whatever the keyword
// count, so metered and unmetered detection share it.
func (d *Detector) presentKeywords(normalized string, meter *budget.Meter) []bool {
	meter.Work(int64(len(normalized)))
	meter.Allocate(int64(len(d.prefilterIndex)))
	present := make([]bool, len(d.prefilterIndex))
	d.prefilter.Walk([]byte(normalized), func(_, _, pattern int64) bool {
		meter.Work(1)
		present[pattern] = true
		return true
	})
	return present
}
