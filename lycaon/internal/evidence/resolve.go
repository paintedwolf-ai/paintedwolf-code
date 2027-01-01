package evidence

import (
	"slices"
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

	if matchedHandle := matchedHandleForPath(ev, path, line, excerpt, handleHint); matchedHandle != "" {
		out.Handle = matchedHandle
		out.Verdict = VerdictMatched
		// Only a verified excerpt is exact: without one the line was seen, not checked.
		if excerpt == "" {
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
		if verified, reason := VerifyRecord(rec, Claim{Handle: handle, Path: path, Line: line, Excerpt: excerpt}); !verified {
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
// it: the newest current record of the file, one that observed its content before one
// that only listed it. Records of different parts of a file do not compete, because no
// line says which one is meant. A check that names the file observed nothing in it.
func observationOfPath(ev Ledger, path string) string {
	handles := ev.byPathOrder[path]
	if len(handles) == 0 {
		handles = ev.ByPath[path]
	}
	listed := ""
	for i := len(handles) - 1; i >= 0; i-- {
		rec, ok := ev.Handles[handles[i]]
		switch {
		case !ok || rec.IsGate():
		case !rec.Survey:
			return handles[i]
		case listed == "":
			listed = handles[i]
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

// showsLine reports whether a record holds the text of the cited line, or any text
// when no line is cited.
func showsLine(rec Record, claimPath string, line int) bool {
	if line <= 0 {
		return len(rec.Body) > 0
	}
	if _, ok := lineContentIndex(rec, claimPath)[line]; ok {
		return true
	}
	if len(rec.LineRanges) != 1 {
		return false
	}
	index := line - rec.LineRanges[0].Start
	return index >= 0 && index < len(rec.Body)
}

// matchedHandleForPath is the record behind a citation that names a place in a file.
// Several current records can hold that place with different text, because the file
// changed between them or a worker read its own copy. Each observed it, so the
// citation stands, on a reading by this session before one by a worker, and on the
// last of those.
func matchedHandleForPath(ev Ledger, path string, line int, excerpt string, handleHint string) string {
	matches := func(handle string) bool { return ExcerptMatchesHandle(ev, handle, path, line, excerpt) }
	if handleHint != "" && matches(handleHint) {
		return handleHint
	}
	handles := ev.byPathOrder[path]
	if len(handles) == 0 {
		handles = ev.ByPath[path]
	}
	best, byWorker := "", false
	for _, handle := range slices.Backward(handles) {
		if best != "" && (!byWorker || IsLegNamespacedHandle(handle)) || !matches(handle) || !showsLine(ev.Handles[handle], path, line) {
			continue
		}
		best, byWorker = handle, IsLegNamespacedHandle(handle)
	}
	if best != "" {
		return best
	}
	if i := slices.IndexFunc(ev.ByPath[path], matches); i >= 0 {
		return ev.ByPath[path][i]
	}
	return ""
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
	handles := ev.ByPath[path]
	for i := len(handles) - 1; i >= 0; i-- {
		handle := handles[i]
		rec, ok := ev.Handles[handle]
		if !ok {
			continue
		}
		if line > 0 && len(rec.LineRanges) > 0 && !LineInRanges(line, rec.LineRanges) {
			continue
		}
		return handle
	}
	if handle, ok := HandleForPath(ev, path); ok {
		return handle
	}
	return ""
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
