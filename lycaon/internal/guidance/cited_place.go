package guidance

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/textfile"
)

// observationOfSameContent settles a coordinate whose handle names another reading
// of the same content: the readings share the digest of the whole file, so the one
// that showed the lines shows what the named one would have. A handle of another
// file, of other content or of another worker's round settles nothing here.
func observationOfSameContent(roots evidence.CitationRoots, finding WorkerFindingInput, ev evidence.Ledger) (evidence.Resolution, bool) {
	named, known := evidence.ResolveHandle(ev, finding.Evidence)
	if !known || named.SourceDelivery == nil || finding.Line <= 0 || strings.TrimSpace(finding.Path) == "" || strings.TrimSpace(finding.Excerpt) != "" {
		return evidence.Resolution{}, false
	}
	path := evidence.ObservationPathKey(roots, ev, named, finding.Path)
	if path == "" {
		return evidence.Resolution{}, false
	}
	pin := named.SourceDelivery.Source
	if pin.SHA256 == "" {
		return evidence.Resolution{}, false
	}
	same := slices.DeleteFunc(currentRecords(ev, path), func(rec evidence.Record) bool {
		return rec.SourceDelivery == nil || rec.SourceDelivery.Source.SHA256 != pin.SHA256 ||
			rec.SourceDelivery.Source.Representation != pin.Representation || handleLeg(rec.Handle) != handleLeg(named.Handle)
	})
	end := max(finding.Line, finding.EndLine)
	out := evidence.Resolution{Path: path, Line: finding.Line, EndLine: finding.EndLine, Verdict: evidence.VerdictBound}
	supporting := func(start, end int, want evidence.CoordinateFact) bool {
		i := slices.IndexFunc(same, func(rec evidence.Record) bool {
			return evidence.CoordinateSupport(rec, path, start, end) == want
		})
		if i >= 0 {
			out.Handle = same[i].Handle
		}
		return i >= 0
	}
	switch {
	case supporting(finding.Line, end, evidence.CoordinateObserved):
	case evidence.UnionObserved(same, path, finding.Line, end) && supporting(finding.Line, finding.Line, evidence.CoordinateObserved):
	case supporting(finding.Line, end, evidence.CoordinateDelivered):
		out.Verdict = evidence.VerdictTraced
	default:
		return evidence.Resolution{}, false
	}
	return out, true
}

func handleLeg(handle string) string {
	return handle[:strings.LastIndexByte(handle, ':')+1]
}

// linesOfOwnWrite settles a coordinate in a file that the session itself wrote, by
// the file as it is now. The digest shows that it still holds what one of those
// writes stored. Text from outside keeps its origin and has to be read. The
// resolution names no handle, because no result displayed the lines.
func linesOfOwnWrite(roots evidence.CitationRoots, finding WorkerFindingInput, ev evidence.Ledger) (evidence.Resolution, bool) {
	if finding.Line <= 0 || strings.TrimSpace(finding.Path) == "" {
		return evidence.Resolution{}, false
	}
	roots = ev.WithOwnFolders(roots)
	key, stored, ok := evidence.OwnWrite(roots, ev, finding.Path)
	if !ok || evidence.ExternalCustody(ev, []string{key}).Held {
		return evidence.Resolution{}, false
	}
	display, data, ok := presentFile(roots, key)
	if !ok || evidence.NormalizeLedgerPath(display) != key || !utf8.Valid(data) {
		return evidence.Resolution{}, false
	}
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	if !slices.Contains(stored, digest) || !handleAllowsOwnWrite(roots, ev, finding, digest) {
		return evidence.Resolution{}, false
	}
	content, excerpt := string(data), strings.TrimSpace(finding.Excerpt)
	out := evidence.Resolution{Path: key, Line: finding.Line, EndLine: finding.EndLine, Excerpt: excerpt, Verdict: evidence.VerdictTraced}
	if max(finding.Line, finding.EndLine) > textfile.CountLines(content) {
		return evidence.Resolution{}, false
	}
	if excerpt != "" {
		if !evidence.ExcerptMeaningful(excerpt) || !quotedAt(display, content, finding.Line, excerpt) {
			return evidence.Resolution{}, false
		}
		out.Verdict = evidence.VerdictMatched
	}
	return out, true
}

// handleAllowsOwnWrite reports whether the citation's handle fits the session's own
// file: none that is known, a command of the session that shows no file of its own,
// or a reading of this file at the present content.
func handleAllowsOwnWrite(roots evidence.CitationRoots, ev evidence.Ledger, finding WorkerFindingInput, digest string) bool {
	named, known := evidence.ResolveHandle(ev, finding.Evidence)
	switch {
	case !known:
		return true
	case evidence.IsLegNamespacedHandle(named.Handle):
		return false
	case named.SourceDelivery != nil:
		return named.SourceDelivery.Source.SHA256 == digest && evidence.ObservationPathKey(roots, ev, named, finding.Path) != ""
	default:
		return evidence.RecordShape(named) == evidence.ShapeCommand && named.PrimaryLedgerPath() == ""
	}
}
