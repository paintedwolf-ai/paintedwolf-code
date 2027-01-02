package evidence

import "strings"

// ResolveObservation binds an explicit handle to its captured observation, even
// after another observation replaces it for unqualified path lookup. A supplied
// handle is provenance, not a hint permitting substitution of another record.
func ResolveObservation(roots CitationRoots, ev Ledger, handle string, triple Triple) Resolution {
	out := Resolution{Handle: handle, Line: triple.Line, Excerpt: strings.TrimSpace(triple.Excerpt), Verdict: VerdictUnverifiable, Reason: VerifyReasonUnknownHandle}
	rec, ok := ResolveHandle(ev, handle)
	if !ok {
		return out
	}
	if ev.BodyUnavailable(handle) {
		out.Path = rec.PrimaryLedgerPath()
		out.Reason = VerifyReasonBodyUnavailable
		return out
	}
	out.Reason = ""
	out.Path = rec.PrimaryLedgerPath()
	if strings.TrimSpace(triple.Path) != "" {
		path := ObservationPathKey(roots, ev, rec, triple.Path)
		if path == "" {
			out.Reason = VerifyReasonSourcePath
			out.Path = NormalizeResolvePath(roots, triple.Path)
			return out
		}
		out.Path = path
	}
	matched, reason := VerifyRecord(rec, Claim{Handle: handle, Path: out.Path, Line: out.Line, Excerpt: out.Excerpt})
	if !matched && out.Excerpt != "" {
		if decoded, ok := DecodeEscapedExcerpt(out.Excerpt); ok {
			if dMatched, _ := VerifyRecord(rec, Claim{Handle: handle, Path: out.Path, Line: out.Line, Excerpt: decoded}); dMatched {
				matched, reason, out.Excerpt = true, "", decoded
			}
		}
	}
	out.Reason = reason
	if matched {
		out.Verdict = VerdictMatched
		if out.Excerpt == "" {
			out.Verdict = VerdictTraced
		}
	} else if out.Excerpt != "" && out.Line > 0 && reason != VerifyReasonSourceRange && ExcerptMeaningful(out.Excerpt) {
		// Re-anchor within the explicit observation when the excerpt matches
		// exactly one delivered line of this record; zero or multiple matches
		// stay VerdictUnverifiable.
		anchors := ExcerptAnchors(rec, out.Path, out.Excerpt)
		anchorExcerpt := out.Excerpt
		if len(anchors) == 0 {
			if decoded, ok := DecodeEscapedExcerpt(out.Excerpt); ok && ExcerptMeaningful(decoded) {
				anchors = ExcerptAnchors(rec, out.Path, decoded)
				anchorExcerpt = decoded
			}
		}
		if len(anchors) == 1 {
			out.LineCorrectedFrom = out.Line
			out.Line = anchors[0]
			out.Excerpt = anchorExcerpt
			out.Reason = ""
			out.Verdict = VerdictMatched
		}
	}
	return out
}
