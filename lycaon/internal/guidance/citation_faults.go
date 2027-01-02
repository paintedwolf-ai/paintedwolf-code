package guidance

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/projectroot"
)

const (
	// citationFaultLine bounds the observed text that a refusal repeats.
	citationFaultLine = 200
	// citationFaultReadings bounds the readings named for one place.
	citationFaultReadings = 4
	// citationFaultAnchors bounds the anchor lines named for one quote.
	citationFaultAnchors = 6
)

// Rejection facts that list the refused citations by what the round observed
// where they point. Each citation stands in one of them, with the result and what
// that result shows in parentheses.
const (
	CitationsUnobserved  = "citations_unobserved"   // no result of the round fits
	CitationsWithoutFile = "citations_without_file" // the named result shows no file; only its handle is listed
	CitationsOtherFile   = "citations_other_file"   // the named result shows another file
	CitationsOtherText   = "citations_other_text"   // the line reads differently
	CitationsOtherLines  = "citations_other_lines"  // other lines of the file were read
	CitationsNoLines     = "citations_no_lines"     // the file is known, and no line of it was read
	CitationsFileGone    = "citations_file_gone"    // the file from an earlier read is no longer on disk
	CitationsUncheckable = "citations_uncheckable"  // the earlier read could not be checked against disk
)

// CitationFaults lists every refused citation under what this round observed at
// the place it names. The worker can then correct all of them at once. The
// observation never changes the report.
func CitationFaults(roots evidence.CitationRoots, findings []WorkerFindingInput, eval WorkerCitationEval, ev evidence.Ledger, uncheckable ...UncheckableObservation) map[string][]string {
	faults := map[string][]string{}
	seen := map[string]bool{}
	for i, res := range eval.Resolutions {
		if i >= len(findings) || res.Verdict.Grounded() {
			continue
		}
		offender := FormatResolutionOffender(res, findings[i])
		if seen[offender] || !slices.Contains(eval.Offenders, offender) {
			continue
		}
		seen[offender] = true
		fact, shown := observedAtPlace(roots, findings[i], ev, uncheckable)
		switch {
		case fact == CitationsWithoutFile:
			offender = shown
		case shown != "":
			offender += " (" + shown + ")"
		}
		if !slices.Contains(faults[fact], offender) {
			faults[fact] = append(faults[fact], offender)
		}
	}
	return faults
}

// observedAtPlace is the fact that lists the finding, and what the round's
// readings show where it points.
func observedAtPlace(roots evidence.CitationRoots, finding WorkerFindingInput, ev evidence.Ledger, uncheckable []UncheckableObservation) (fact, shown string) {
	path, line := strings.TrimSpace(finding.Path), finding.Line
	if p, n, ok := evidence.SplitPathLineToken(path); ok {
		path, line = p, cmp.Or(line, n)
	}
	if handle := strings.TrimSpace(finding.Evidence); handle != "" {
		if _, known := evidence.ResolveHandle(ev, handle); !known {
			if obs, ok := matchUncheckableByHandle(handle, uncheckable); ok {
				return uncheckableFault(path, obs)
			}
		}
	}
	key := evidence.LedgerPathKey(roots, path, ev.ByPath)
	if path == "" || key == "" {
		if path != "" {
			if obs, ok := matchUncheckableByPath(roots, path, uncheckable); ok {
				return uncheckableFault(path, obs)
			}
		}
		rec, known := evidence.ResolveHandle(ev, finding.Evidence)
		switch {
		case !known:
			return CitationsUnobserved, ""
		case rec.PrimaryLedgerPath() == "":
			return CitationsWithoutFile, rec.Handle
		default:
			return CitationsOtherFile, rec.Handle + ": " + rec.PrimaryLedgerPath()
		}
	}
	if namedRec, known := evidence.ResolveHandle(ev, finding.Evidence); known && evidence.ObservationPathKey(roots, ev, namedRec, path) == "" {
		return CitationsOtherFile, wrongHandleSummary(namedRec, ev, key, line)
	}
	quoteNote := excerptLocationsNote(ev, key, finding.Excerpt)
	var readings []string
	for _, handle := range slices.Backward(ev.ByPath[key]) {
		rec, ok := evidence.ResolveHandle(ev, handle)
		if !ok || rec.Survey || rec.SupersededBy != "" {
			continue
		}
		if text, found := rec.LineAt(key, line); found && line > 0 {
			return CitationsOtherText, appendQuoteNote(fmt.Sprintf("%s: %q", rec.Handle, shortLine(text)), quoteNote)
		}
		if ranges := observedLineRanges(rec); ranges != "" && len(readings) < citationFaultReadings {
			readings = append(readings, rec.Handle+": "+ranges)
		}
	}
	if len(readings) == 0 {
		return CitationsNoLines, ""
	}
	return CitationsOtherLines, appendQuoteNote(strings.Join(readings, ", "), quoteNote)
}

func wrongHandleSummary(namedRec evidence.Record, ev evidence.Ledger, key string, line int) string {
	namedDesc := namedRec.Handle + ": no file"
	if p := namedRec.PrimaryLedgerPath(); p != "" {
		namedDesc = namedRec.Handle + ": " + p
	}
	var showingLine, showingFile []string
	for _, handle := range evidence.HandlesForPath(ev, key) {
		rec, ok := evidence.ResolveHandle(ev, handle)
		if !ok || rec.Survey || rec.SupersededBy != "" {
			continue
		}
		if line > 0 {
			if _, found := rec.LineAt(key, line); found {
				if len(showingLine) < citationFaultReadings {
					showingLine = append(showingLine, rec.Handle)
				}
				continue
			}
			if ranges := observedLineRanges(rec); ranges != "" && len(showingFile) < citationFaultReadings {
				showingFile = append(showingFile, rec.Handle+": "+ranges)
			}
			continue
		}
		if len(showingFile) < citationFaultReadings {
			showingFile = append(showingFile, rec.Handle)
		}
	}
	switch {
	case len(showingLine) > 0:
		return fmt.Sprintf("%s; line %d in %s", namedDesc, line, strings.Join(showingLine, ", "))
	case line <= 0 && len(showingFile) > 0:
		return fmt.Sprintf("%s; %s in %s", namedDesc, key, strings.Join(showingFile, ", "))
	case len(showingFile) > 0:
		return fmt.Sprintf("%s; read %s", namedDesc, strings.Join(showingFile, ", "))
	default:
		return namedDesc
	}
}

func excerptLocationsNote(ev evidence.Ledger, key, excerpt string) string {
	excerpt = strings.TrimSpace(excerpt)
	if excerpt == "" {
		return ""
	}
	places := findExcerptPlaces(ev, key, excerpt)
	meaningful := evidence.ExcerptMeaningful(excerpt)
	if len(places) == 0 {
		if decoded, ok := evidence.DecodeEscapedExcerpt(excerpt); ok {
			places = findExcerptPlaces(ev, key, decoded)
			meaningful = meaningful || evidence.ExcerptMeaningful(decoded)
		}
	}
	if !meaningful {
		return ""
	}
	if len(places) == 0 {
		return "quote not shown in this file"
	}
	if len(places) > citationFaultAnchors {
		return "quote at " + strings.Join(places[:citationFaultAnchors], ", ") + "…"
	}
	return "quote at " + strings.Join(places, ", ")
}

func findExcerptPlaces(ev evidence.Ledger, key, excerpt string) []string {
	seenLine := map[int]bool{}
	var places []string
	for _, handle := range evidence.HandlesForPath(ev, key) {
		rec, ok := evidence.ResolveHandle(ev, handle)
		if !ok || rec.Survey || rec.SupersededBy != "" {
			continue
		}
		for _, anchor := range evidence.ExcerptAnchors(rec, key, excerpt) {
			if seenLine[anchor] {
				continue
			}
			seenLine[anchor] = true
			places = append(places, fmt.Sprintf("%s:%d", rec.Handle, anchor))
		}
	}
	return places
}

func appendQuoteNote(base, quoteNote string) string {
	if quoteNote == "" {
		return base
	}
	return base + "; " + quoteNote
}

func shortLine(text string) string {
	runes := []rune(strings.TrimSpace(text))
	if len(runes) > citationFaultLine {
		return string(runes[:citationFaultLine]) + "…"
	}
	return string(runes)
}

func uncheckableFault(citedPath string, obs UncheckableObservation) (fact, shown string) {
	fact = CitationsUncheckable
	if obs.Gone {
		fact = CitationsFileGone
	}
	if strings.TrimSpace(citedPath) == "" && strings.TrimSpace(obs.Path) != "" {
		return fact, obs.Path + ": " + obs.Reason
	}
	return fact, obs.Reason
}

func matchUncheckableByHandle(handle string, list []UncheckableObservation) (UncheckableObservation, bool) {
	for _, obs := range list {
		if strings.EqualFold(strings.TrimSpace(obs.Handle), handle) {
			return obs, true
		}
	}
	return UncheckableObservation{}, false
}

func matchUncheckableByPath(roots evidence.CitationRoots, citedPath string, list []UncheckableObservation) (UncheckableObservation, bool) {
	want := canonicalUncheckablePath(roots, citedPath)
	if want == "" {
		return UncheckableObservation{}, false
	}
	for _, obs := range list {
		if canonicalUncheckablePath(roots, obs.Path) == want {
			return obs, true
		}
	}
	return UncheckableObservation{}, false
}

func canonicalUncheckablePath(roots evidence.CitationRoots, raw string) string {
	norm := evidence.NormalizeLedgerPath(raw)
	if norm == "" {
		return ""
	}
	if area, rel, ok := projectroot.SessionAddress(norm); ok {
		return "@" + area + "/" + rel
	}
	if resolved := evidence.NormalizeResolvePath(roots, norm); resolved != "" {
		return resolved
	}
	return norm
}
