package guidance

import (
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/pkg/api"
)

// BuildObservedAutobindGrounding attaches ledger-bound citation provenance.
func BuildObservedAutobindGrounding(roots evidence.CitationRoots, ev evidence.Ledger, report CoordinatorCompletionReport) *api.CitationGrounding {
	g := &api.CitationGrounding{Traced: false, HostAssembled: true}
	g.CitedEvidence = observedCitedEvidenceForWire(roots, ev, report.CitedEvidence)
	if len(report.CitedURLs) > 0 {
		g.CitedURLs = append([]string(nil), report.CitedURLs...)
	}
	FillObservedSamples(g, ev)
	StampEvidenceRecords(g, ev)
	if report.Verification != nil && report.Verification.Valid() {
		g.Verification = &api.CitationVerification{Method: report.Verification.Method, Reason: report.Verification.Reason}
	}
	return g
}

// observedCitedEvidenceForWire resolves path citations to ledger records.
func observedCitedEvidenceForWire(roots evidence.CitationRoots, ev evidence.Ledger, cited []CoordinatorCitedEvidence) []api.CitationGroundingCitedEvidence {
	if len(cited) == 0 {
		return nil
	}
	out := make([]api.CitationGroundingCitedEvidence, 0, len(cited))
	for _, c := range cited {
		path := evidence.ResolvePathKey(roots, c.Path, ev.ByPath)
		if path == "" {
			handle := strings.TrimSpace(c.Evidence)
			if rec, ok := ev.Handles[handle]; ok && handle != "" && !rec.IsGate() && !ev.BodyUnavailable(handle) {
				out = append(out, api.CitationGroundingCitedEvidence{
					Handle:  handle,
					Verdict: api.CitationVerdictTraced,
				})
			}
			continue
		}
		handle, ok := evidence.HandleForPath(ev, path)
		if !ok {
			continue
		}
		out = append(out, api.CitationGroundingCitedEvidence{
			Handle:  handle,
			Path:    path,
			Line:    c.Line,
			EndLine: c.EndLine,
			Excerpt: strings.TrimSpace(c.Excerpt),
			// The host chose this source: fallback provenance, not a claim match.
			Verdict:  api.CitationVerdictTraced,
			Openable: evidence.IsOpenablePath(roots, path),
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
