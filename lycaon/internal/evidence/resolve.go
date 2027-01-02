package evidence

import (
	"strings"

	"github.com/lycaon/lycaon/internal/sandbox"
)

// Verdict is the resolver outcome. Grounded reports which values accept the
// citation; the rest block the strict completion paths.
type Verdict string

const (
	VerdictMatched      Verdict = "matched"
	VerdictTraced       Verdict = "traced"
	VerdictUnverifiable Verdict = "unverifiable"
	// VerdictBound is a unique host recovery of a loose citation.
	VerdictBound Verdict = "bound"
	// VerdictAmbiguous is a quote without a path that several places hold.
	VerdictAmbiguous Verdict = "ambiguous"
)

// Grounded reports whether the verdict accepts the citation.
func (v Verdict) Grounded() bool {
	switch v {
	case VerdictMatched, VerdictTraced, VerdictBound:
		return true
	default:
		return false
	}
}

// Triple is the semantic claim shape agents cite: path, line, excerpt.
type Triple struct {
	Path    string
	Line    int
	Excerpt string
}

// Resolution is host-minted provenance for one triple resolution.
type Resolution struct {
	Handle            string
	Path              string
	Line              int
	EndLine           int // closes a validated inclusive range; zero otherwise
	LineCorrectedFrom int
	Excerpt           string
	Verdict           Verdict
	Reason            string
}

// Resolve binds a citation triple against the path-indexed ledger.
func Resolve(
	roots CitationRoots,
	triple Triple,
	ev Ledger,
	handleHint string,
) Resolution {
	path := ResolvePathKey(roots, triple.Path, ev.ByPath)
	line := triple.Line
	excerpt := strings.TrimSpace(triple.Excerpt)
	out := Resolution{
		Path:    path,
		Line:    line,
		Excerpt: excerpt,
	}

	if path == "" || ev.ByPath == nil {
		out.Verdict = VerdictUnverifiable
		return out
	}
	handles := ev.ByPath[path]
	if len(handles) == 0 {
		out.Verdict = VerdictUnverifiable
		return out
	}
	if line <= 0 && excerpt == "" {
		out.Handle = observationOfPath(ev, path)
		out.Verdict = VerdictUnverifiable
		if out.Handle != "" {
			out.Verdict = VerdictTraced
		}
		return out
	}

	matchedHandle := matchedHandleForPath(ev, path, line, excerpt, handleHint)
	if matchedHandle == "" && excerpt != "" {
		if decoded, ok := DecodeEscapedExcerpt(excerpt); ok {
			if dh := matchedHandleForPath(ev, path, line, decoded, handleHint); dh != "" {
				matchedHandle = dh
				out.Excerpt = decoded
			}
		}
	}
	if matchedHandle != "" {
		out.Handle = matchedHandle
		out.Verdict = VerdictMatched
		// Only a verified excerpt is exact: without one the line was seen, not checked.
		if out.Excerpt == "" {
			out.Verdict = VerdictTraced
		}
		if hint := strings.TrimSpace(handleHint); hint != "" && hint != matchedHandle {
			out.Verdict = VerdictBound
		}
		return out
	}

	if anchor, handle, ok := reanchorExcerpt(ev, path, excerpt); ok {
		out.LineCorrectedFrom, out.Line, out.Handle, out.Verdict = line, anchor, handle, VerdictMatched
		if hint := strings.TrimSpace(handleHint); hint != "" && hint != handle {
			out.Verdict = VerdictBound
		}
		return out
	}
	if decoded, ok := DecodeEscapedExcerpt(excerpt); ok {
		if anchor, handle, ok := reanchorExcerpt(ev, path, decoded); ok {
			out.LineCorrectedFrom, out.Line, out.Handle, out.Excerpt, out.Verdict = line, anchor, handle, decoded, VerdictMatched
			if hint := strings.TrimSpace(handleHint); hint != "" && hint != handle {
				out.Verdict = VerdictBound
			}
			return out
		}
	}

	if excerpt != "" && excerptMatchesOtherPath(ev, path, line, excerpt) {
		out.Verdict = VerdictUnverifiable
		return out
	}

	handle := bestHandleForPath(ev, path, line, handleHint)
	rec, ok := ResolveHandle(ev, handle)
	if !ok {
		out.Verdict = VerdictUnverifiable
		return out
	}
	out.Handle = handle
	if line > 0 && CoordinateSupport(rec, path, line, line) == CoordinateUnsupported {
		out.Verdict = VerdictUnverifiable
		out.Reason = VerifyReasonSourceRange
		return out
	}
	if excerpt != "" {
		verified, reason := VerifyRecord(rec, Claim{Handle: handle, Path: path, Line: line, Excerpt: excerpt})
		if !verified {
			if decoded, ok := DecodeEscapedExcerpt(excerpt); ok {
				if dVerified, _ := VerifyRecord(rec, Claim{Handle: handle, Path: path, Line: line, Excerpt: decoded}); dVerified {
					verified, reason, out.Excerpt = true, "", decoded
				}
			}
		}
		if !verified {
			out.Verdict = VerdictUnverifiable
			if reason != "" {
				out.Reason = reason
			} else {
				out.Reason = VerifyReasonSourceExcerpt
			}
			return out
		}
	}
	out.Verdict = VerdictTraced
	return out
}

// observationOfPath is the record behind a citation that names a file and nothing in
// it: the first record of the file that observed its content, otherwise the first that
// only listed it. Records of different parts of a file do not compete, because no
// line says which one is meant. A check that names the file observed nothing in it.
func observationOfPath(ev Ledger, path string) string {
	listed := ""
	for _, handle := range HandlesForPath(ev, path) {
		rec := ev.Handles[handle]
		switch {
		case rec.IsGate():
		case !rec.Survey:
			return handle
		case listed == "":
			listed = handle
		}
	}
	return listed
}

// NormalizeResolvePath spells a citation path token as the ledger writer keys
// it (CustodyKey), whether or not any ledger holds it. Parent traversal has no
// spelling.
func NormalizeResolvePath(roots CitationRoots, raw string) string {
	token := NormalizeLedgerPath(raw)
	if token == "" || sandbox.HasParentTraversal(token) {
		return ""
	}
	return CustodyKey(roots, token)
}

// placeSupport ranks how a record stands behind a cited place: 3 when it holds the
// quoted text at that line, 2 when it shows the line, 1 when it changed the file without reporting lines, 0 when it says
// nothing about the place.
func placeSupport(rec Record, path string, line int, excerpt string) int {
	if HoldsTextAt(rec, path, line, excerpt) {
		return 3
	}
	if line <= 0 {
		return min(len(rec.Body), 1)
	}
	switch CoordinateSupport(rec, path, line, line) {
	case CoordinateObserved, CoordinateDelivered:
		return 2
	case CoordinateOnMutatedPath:
		return 1
	default:
		return 0
	}
}

// matchedHandleForPath is the record behind a citation that names a place in a file.
// Several current records can match it, even with different text at that place,
// because the file changed between them or a worker read its own copy. The citation
// stands on the one that says most about the place: one that holds the quotation at
// that line, then a reading that shows the line, then a change of the file, then any other match. Among equals it is the first in
// the order of HandlesForPath.
func matchedHandleForPath(ev Ledger, path string, line int, excerpt string, handleHint string) string {
	if handleHint != "" && ExcerptMatchesHandle(ev, handleHint, path, line, excerpt) {
		return handleHint
	}
	best, bestSupport := "", -1
	for _, handle := range HandlesForPath(ev, path) {
		if !ExcerptMatchesHandle(ev, handle, path, line, excerpt) {
			continue
		}
		if support := placeSupport(ev.Handles[handle], path, line, excerpt); support > bestSupport {
			best, bestSupport = handle, support
		}
	}
	return best
}

func excerptMatchesOtherPath(ev Ledger, citedPath string, line int, excerpt string) bool {
	excerpt = strings.TrimSpace(excerpt)
	if excerpt == "" || ev.ByPath == nil {
		return false
	}
	for path, handles := range ev.ByPath {
		if path == citedPath {
			continue
		}
		for _, handle := range handles {
			if ExcerptMatchesHandle(ev, handle, path, line, excerpt) {
				return true
			}
		}
	}
	return false
}

func bestHandleForPath(ev Ledger, path string, line int, handleHint string) string {
	if hint := validHandleHintForPath(ev, path, handleHint); hint != "" {
		return hint
	}
	for _, handle := range HandlesForPath(ev, path) {
		if ranges := ev.Handles[handle].LineRanges; line > 0 && len(ranges) > 0 && !LineInRanges(line, ranges) {
			continue
		}
		return handle
	}
	handle, _ := HandleForPath(ev, path)
	return handle
}

func validHandleHintForPath(ev Ledger, path, handleHint string) string {
	handleHint = strings.TrimSpace(handleHint)
	if handleHint == "" {
		return ""
	}
	if _, ok := ResolveHandle(ev, handleHint); !ok {
		return ""
	}
	for _, handle := range ev.ByPath[path] {
		if handle == handleHint {
			return handleHint
		}
	}
	return ""
}
