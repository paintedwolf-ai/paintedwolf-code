package guidance

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/pkg/api"
)

// bindLooseCitation binds an unverifiable citation to a unique matching ledger record.
func bindLooseCitation(roots evidence.CitationRoots, finding WorkerFindingInput, ev evidence.Ledger, res evidence.Resolution) evidence.Resolution {
	bound := bindLooseCitationAsWritten(roots, finding, ev, res)
	if bound.Verdict != evidence.VerdictUnverifiable {
		return bound
	}
	if decoded, ok := evidence.DecodeEscapedExcerpt(finding.Excerpt); ok {
		decodedFinding := finding
		decodedFinding.Excerpt = decoded
		if decodedBound := bindLooseCitationAsWritten(roots, decodedFinding, ev, res); decodedBound.Verdict != evidence.VerdictUnverifiable {
			if decodedBound.Verdict.Grounded() {
				decodedBound.Excerpt = decoded
			}
			return decodedBound
		}
	}
	return bound
}

func bindLooseCitationAsWritten(roots evidence.CitationRoots, finding WorkerFindingInput, ev evidence.Ledger, res evidence.Resolution) evidence.Resolution {
	candidates := ledgerRecordsMatching(roots, finding, ev)
	switch len(candidates) {
	case 0:
		if match, count := reanchorLooseCitation(roots, finding, ev); count == 1 {
			res.Handle = match.handle
			if strings.TrimSpace(res.Path) == "" {
				res.Path = match.path
			}
			res.LineCorrectedFrom = match.citedLine
			res.Line = match.anchorLine
			res.Verdict = evidence.VerdictBound
			return res
		} else if count > 1 {
			res.Verdict = evidence.VerdictAmbiguous
			return res
		}
		return res
	case 1:
		res.Handle = candidates[0]
		if strings.TrimSpace(res.Path) == "" {
			if rec, ok := evidence.ResolveHandle(ev, candidates[0]); ok {
				res.Path = rec.PrimaryLedgerPath()
			}
		}
		res.Verdict = evidence.VerdictBound
		return res
	default:
		res.Verdict = evidence.VerdictAmbiguous
		return res
	}
}

type looseReanchorMatch struct {
	handle     string
	path       string
	citedLine  int
	anchorLine int
}

// reanchorLooseCitation locates a unique handle and line when a finding cites an
// excerpt whose line number drifted within the observed read.
func reanchorLooseCitation(roots evidence.CitationRoots, finding WorkerFindingInput, ev evidence.Ledger) (looseReanchorMatch, int) {
	line := finding.Line
	excerpt := strings.TrimSpace(finding.Excerpt)
	normPath := citationPathFilter(roots, finding.Path, &line)
	if line <= 0 || excerpt == "" || !evidence.ExcerptMeaningful(excerpt) {
		return looseReanchorMatch{}, 0
	}
	var match looseReanchorMatch
	totalMatches := 0
	for _, handle := range evidence.HandlesSorted(ev) {
		rec, ok := evidence.ResolveHandle(ev, handle)
		if !ok || rec.IsGate() || rec.SupersededBy != "" || ev.BodyUnavailable(handle) {
			continue
		}
		if normPath != "" && rec.PrimaryLedgerPath() != normPath {
			continue
		}
		anchor, count := evidence.ReanchorExcerptInHandle(ev, handle, rec.PrimaryLedgerPath(), excerpt)
		if count == 0 {
			continue
		}
		totalMatches += count
		if totalMatches == 1 {
			match = looseReanchorMatch{
				handle:     handle,
				path:       rec.PrimaryLedgerPath(),
				citedLine:  line,
				anchorLine: anchor,
			}
		}
	}
	if totalMatches != 1 {
		return looseReanchorMatch{}, totalMatches
	}
	return match, 1
}

// ledgerRecordsMatching returns handles of ledger records satisfying all supplied finding fields.
func ledgerRecordsMatching(roots evidence.CitationRoots, finding WorkerFindingInput, ev evidence.Ledger) []string {
	line := finding.Line
	excerpt := strings.TrimSpace(finding.Excerpt)
	// A trivially short excerpt never grounds, so it never binds either.
	if excerpt != "" && !evidence.ExcerptMeaningful(excerpt) {
		return nil
	}
	normPath := citationPathFilter(roots, finding.Path, &line)
	if normPath == "" && excerpt == "" {
		return nil
	}
	var out []string
	for _, handle := range evidence.HandlesSorted(ev) {
		rec, ok := evidence.ResolveHandle(ev, handle)
		if !ok || rec.IsGate() || rec.SupersededBy != "" || ev.BodyUnavailable(handle) {
			continue
		}
		if normPath != "" && rec.PrimaryLedgerPath() != normPath {
			continue
		}
		if line > 0 && len(rec.LineRanges) > 0 && !evidence.LineInRanges(line, rec.LineRanges) {
			continue
		}
		if excerpt != "" {
			checkLine := line
			if len(rec.LineRanges) == 0 {
				checkLine = 0
			}
			if !evidence.ExcerptMatchesHandle(ev, handle, rec.PrimaryLedgerPath(), checkLine, excerpt) {
				continue
			}
		}
		out = append(out, handle)
	}
	return out
}

// citationPathFilter keeps handle recovery unconstrained by a path.
func citationPathFilter(roots evidence.CitationRoots, raw string, line *int) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if evidence.HandleGrammar.MatchString(raw) {
		return ""
	}
	if p, ln, ok := evidence.SplitPathLineToken(raw); ok {
		raw = p
		if line != nil && *line <= 0 {
			*line = ln
		}
	}
	return evidence.NormalizeResolvePath(roots, raw)
}

// BindAdvisoryTokens formats the audit advisory for every host-bound citation in a
// resolution set: "bound <cited> → <handle>". A bind is advisory, not a reject — it
// never increments the friction counters.
func BindAdvisoryTokens(resolved []evidence.Resolution) []string {
	var out []string
	for _, res := range resolved {
		if res.Verdict != evidence.VerdictBound {
			continue
		}
		cited := FormatResolutionOffender(res, WorkerFindingInput{})
		handle := strings.TrimSpace(res.Handle)
		if handle == "" {
			out = append(out, fmt.Sprintf("bound %s", cited))
			continue
		}
		out = append(out, fmt.Sprintf("bound %s → %s", cited, handle))
	}
	return out
}

// WireCitationVerdict maps an internal resolver verdict to the citation wire enum.
// Host-bound citations are grounded, so they surface as matched on the wire (the
// bind advisory carries the provenance distinction); ambiguous never reaches the
// wire because it is filtered as a reject upstream.
func WireCitationVerdict(v evidence.Verdict) api.CitationVerdict {
	if v == evidence.VerdictBound {
		return api.CitationVerdictMatched
	}
	return api.CitationVerdict(v)
}
