package guidance

import (
	"slices"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/pkg/api"
)

// Unscoped worker-leg ledgers contain only their supplied legs. Once a
// coordinator intent is known, earlier observations require a resolved citation.
func (ev CloseoutEvidence) ledgerForReport(cited map[string]bool) evidence.Ledger {
	if ev.currentHandles == nil {
		return ev.Ledger
	}
	var rows []evidence.Record
	unavailable := map[string]struct{}{}
	for _, handle := range evidence.HandlesSorted(ev.Ledger) {
		if !ev.currentHandles[handle] && !cited[handle] {
			continue
		}
		rows = append(rows, ev.Handles[handle])
		if ev.BodyUnavailable(handle) {
			unavailable[handle] = struct{}{}
		}
	}
	return evidence.AssembleLedgerWithUnavailable(rows, unavailable)
}

func (ev CloseoutEvidence) BindCurrentSample(report CoordinatorCompletionReport, roots evidence.CitationRoots) (CoordinatorCompletionReport, *api.CitationGrounding) {
	fresh := ev.ledgerForReport(nil)
	report = BindObservedSample(report, fresh, roots)
	grounding := BuildObservedAutobindGrounding(roots, fresh, report)
	ev.StampInspection(grounding)
	return report, grounding
}

// StampInspection records tool observations without interpreting the answer's prose.
func (ev CloseoutEvidence) StampInspection(g *api.CitationGrounding) {
	if g == nil || ev.currentHandles == nil {
		return
	}
	cited := citedHandles(g)
	var basis api.SourceInspectionBasis
	hasSource := false
	for _, handle := range evidence.HandlesSorted(ev.Ledger) {
		if hasSource && !ev.currentHandles[handle] && !cited[handle] {
			continue
		}
		rec := ev.Handles[handle]
		paths := evidence.ContentPathsForRecord(rec)
		if rec.Kind == "summary" && rec.Path != "" && len(paths) == 0 {
			paths = evidence.DisplayPathsForRecord(rec)
		}
		if len(paths) == 0 || ev.BodyUnavailable(handle) {
			continue
		}
		hasSource = true
		target := &basis.Inspected
		if !ev.currentHandles[handle] {
			if !cited[handle] {
				continue
			}
			target = &basis.Reused
		}
		slices.Sort(paths)
		for _, path := range paths {
			ranges := rec.LineRanges
			if len(ranges) == 0 || len(paths) > 1 {
				ranges = []evidence.LineRange{{}}
			}
			for _, lines := range ranges {
				if len(*target) >= maxWireEvidenceRecords {
					basis.Omitted++
					continue
				}
				*target = append(*target, api.CitationGroundingEvidenceRecord{Handle: handle, Kind: rec.Kind, Path: path, Line: lines.Start, LineEnd: lines.End})
			}
		}
	}
	if hasSource {
		g.InspectionBasis = &basis
	}
}
