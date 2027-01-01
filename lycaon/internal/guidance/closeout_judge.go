package guidance

import (
	"strings"

	"github.com/lycaon/lycaon/internal/citationmd"
	"github.com/lycaon/lycaon/internal/evidence"
)

// CloseoutJudge holds the evidence one reading of a closeout is judged by.
type CloseoutJudge struct {
	Roots       evidence.CitationRoots
	SurfaceID   string
	Evidence    CloseoutEvidence
	Presentable []string
}

// count is how many of the draft's references are open, damaged ones included, and
// how many name something observed.
func (j *CloseoutJudge) count(draft CloseoutDraft) (open, observed int) {
	resolved := ResolveDraftCitations(j.Roots, j.SurfaceID, draft, j.Evidence, j.Presentable)
	open = len(draft.Issues) + len(resolved.Rejected())
	cited, urls, _ := AcceptedDraftReferences(draft, resolved)
	return open, len(cited) + len(urls)
}

// refusesAnswer says why a whole answer may not stand in for the retained one: it
// would leave more references open, or it says something else and names nothing
// observed, as a remark about the repair does.
func (j *CloseoutJudge) refusesAnswer(retained, next CloseoutDraft, opts citationmd.Options) RepairDefectReason {
	same := citationmd.SameNarrative(retained.Parsed, next.Parsed)
	if j == nil {
		if same {
			return ""
		}
		return RepairNothingObserved
	}
	before, _ := j.count(j.narrow(retained, opts))
	after, observed := j.count(j.narrow(next, opts))
	switch {
	case !same && observed == 0:
		return RepairNothingObserved
	case after > before:
		return RepairMoreOpen
	}
	return ""
}

// narrow cuts each rejected coordinate down to the cited lines its own source showed.
// That keeps what the citation proves and claims nothing new, so it needs no answer
// from the model. Any other replacement would choose a source, which is the model's.
func (j *CloseoutJudge) narrow(draft CloseoutDraft, opts citationmd.Options) CloseoutDraft {
	resolved := ResolveDraftCitations(j.Roots, j.SurfaceID, draft, j.Evidence, j.Presentable)
	rejected := map[int]bool{}
	for _, outcome := range resolved.Rejected() {
		rejected[outcome.OccurrenceIndex] = true
	}
	var repairs []citationmd.Repair
	for _, occurrence := range draft.Occurrences {
		if !rejected[occurrence.Index] || occurrence.RepairID == "" || occurrence.Citation == nil {
			continue
		}
		if shown, ok := shownLines(j.Roots, j.Evidence.Ledger, *occurrence.Citation); ok {
			repairs = append(repairs, citationmd.Repair{Target: occurrence.RepairID, Citation: &shown})
		}
	}
	if len(repairs) == 0 {
		return draft
	}
	narrowed, defects := applyCitationRepairs(draft, repairs, RetainedCloseout{}, opts)
	if len(defects) > 0 {
		return draft
	}
	return narrowed
}

// shownLines is the citation with only those of its lines that its source showed
// numbered. A named observation answers for itself; a path answers through its current
// observations. ok is false when none was shown or the text was quoted too.
func shownLines(roots evidence.CitationRoots, ev evidence.Ledger, citation citationmd.Citation) (citationmd.Citation, bool) {
	if citation.Line <= 0 || citation.Excerpt != "" {
		return citationmd.Citation{}, false
	}
	path, candidates := resolveWrittenPath(roots, ev, citation.Path)
	if len(candidates) > 0 {
		return citationmd.Citation{}, false
	}
	var records []evidence.Record
	if handle := strings.TrimSpace(citation.Handle); handle != "" {
		named, known := evidence.ResolveHandle(ev, handle)
		if !known || named.IsGate() {
			return citationmd.Citation{}, false
		}
		if path == "" {
			path = named.Path
		} else if path = evidence.ObservationPathKey(roots, ev, named, path); path == "" {
			return citationmd.Citation{}, false
		}
		records = []evidence.Record{named}
	} else {
		path = evidence.LedgerPathKey(roots, path, ev.ByPath)
		records = currentRecords(ev, path)
	}
	run, ok := evidence.LongestObservedRun(records, path, citation.Line, max(citation.EndLine, citation.Line))
	if !ok {
		return citationmd.Citation{}, false
	}
	citation.Line, citation.EndLine = run.Start, 0
	if run.End > run.Start {
		citation.EndLine = run.End
	}
	return citation, true
}

// currentRecords are a path's observations that still describe the file, in
// the order of HandlesForPath.
func currentRecords(ev evidence.Ledger, path string) []evidence.Record {
	var records []evidence.Record
	for _, handle := range evidence.HandlesForPath(ev, path) {
		if rec, ok := evidence.ResolveHandle(ev, handle); ok && rec.SupersededBy == "" && !rec.IsGate() {
			records = append(records, rec)
		}
	}
	return records
}
