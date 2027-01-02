package guidance

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/pkg/api"
)

// WorkerFindingInput is one typed finding citation from a completion report.
type WorkerFindingInput struct {
	Path     string
	Evidence string // optional handle hint for evidence.Resolve
	Line     int
	EndLine  int // closes an inclusive range; zero means one line or none
	Excerpt  string
}

// WorkerCitationEval is the outcome of typed worker citation grounding.
type WorkerCitationEval struct {
	Code                 string
	Offenders            []string
	UnobservedURLs       []string
	Resolutions          []evidence.Resolution
	ProseDuplicateTokens []string
	ProseDuplicateCount  int
	ProseAdvisoryTokens  []string
	ProseAdvisoryCount   int
	BindAdvisoryTokens   []string
	BindAdvisoryCount    int
	SurveyAdvisoryTokens []string
	SurveyAdvisoryCount  int
}

// EvaluateWorkerCitations checks typed report fields against captured evidence.
func EvaluateWorkerCitations(
	roots evidence.CitationRoots,
	findings []WorkerFindingInput,
	citedURLs []string,
	narrative WorkerNarrativeInput,
	ev evidence.Ledger,
) WorkerCitationEval {
	unobservedURLs := citedURLHandleOffenders(citedURLs, ev)
	resolved, unverifiable, survey, surfaceUngrounded, pageMeasure := resolveWorkerFindingCitations(roots, findings, ev)
	if len(surfaceUngrounded) > 0 {
		return WorkerCitationEval{
			Code:                 policycode.SurfaceClaimUngrounded.String(),
			Offenders:            surfaceUngrounded,
			UnobservedURLs:       unobservedURLs,
			Resolutions:          resolved,
			SurveyAdvisoryTokens: survey,
			SurveyAdvisoryCount:  len(survey),
		}
	}
	if len(pageMeasure) > 0 {
		return WorkerCitationEval{
			Code:                 policycode.PageMeasureUngrounded.String(),
			Offenders:            pageMeasure,
			UnobservedURLs:       unobservedURLs,
			Resolutions:          resolved,
			SurveyAdvisoryTokens: survey,
			SurveyAdvisoryCount:  len(survey),
		}
	}
	if len(unverifiable) > 0 {
		return WorkerCitationEval{
			Code:                 policycode.WorkerEvidenceHandleUnknown.String(),
			Offenders:            unverifiable,
			UnobservedURLs:       unobservedURLs,
			Resolutions:          resolved,
			SurveyAdvisoryTokens: survey,
			SurveyAdvisoryCount:  len(survey),
		}
	}
	if len(unobservedURLs) > 0 {
		return WorkerCitationEval{
			Code:           policycode.WorkerUrlNotObserved.String(),
			Offenders:      unobservedURLs,
			UnobservedURLs: unobservedURLs,
			Resolutions:    resolved,
		}
	}
	typed := BuildWorkerTypedChannel(roots, ev, findings, citedURLs)
	proseEval := EvaluateWorkerProseLeaks(narrative, ev, typed)
	bound := BindAdvisoryTokens(resolved)
	return WorkerCitationEval{
		Resolutions:          resolved,
		UnobservedURLs:       unobservedURLs,
		ProseDuplicateTokens: proseEval.DuplicateTokens,
		ProseDuplicateCount:  len(proseEval.DuplicateTokens),
		ProseAdvisoryTokens:  proseEval.AdvisoryLeakTokens,
		ProseAdvisoryCount:   len(proseEval.AdvisoryLeakTokens),
		BindAdvisoryTokens:   bound,
		BindAdvisoryCount:    len(bound),
		SurveyAdvisoryTokens: survey,
		SurveyAdvisoryCount:  len(survey),
	}
}

// CitedLineUnobserved reports a finding whose source was observed but whose line was
// not, and how the finding named it. Quoted text is a claim of its own, and damaged
// evidence says nothing about its lines, so both stay as written.
func CitedLineUnobserved(roots evidence.CitationRoots, finding WorkerFindingInput, ev evidence.Ledger) (string, bool) {
	handle := strings.TrimSpace(finding.Evidence)
	if finding.Line <= 0 || strings.TrimSpace(finding.Excerpt) != "" || ev.BodyUnavailable(handle) {
		return "", false
	}
	unverifiable := func(f WorkerFindingInput) []string {
		_, offenders, _, _, _ := resolveWorkerFindingCitations(roots, []WorkerFindingInput{f}, ev)
		return offenders
	}
	offenders := unverifiable(finding)
	finding.Line, finding.EndLine = 0, 0
	if len(offenders) == 0 || len(unverifiable(finding)) > 0 {
		return "", false
	}
	return offenders[0], true
}

// LedgerHasSurveyHandle reports whether the ledger contains a successful survey-kind handle.
func LedgerHasSurveyHandle(ev evidence.Ledger) bool {
	binding := evidence.ActiveBinding()
	for _, rec := range ev.Handles {
		if binding != nil && binding.IsSurveyKind(rec.Kind) {
			return true
		}
	}
	return false
}

// EvaluateSurfaceClaimComplete requires a capture for visual work.
func EvaluateSurfaceClaimComplete(legStatus string, ev evidence.Ledger) (code string, offenders []string) {
	if !strings.EqualFold(strings.TrimSpace(legStatus), string(api.CompletionLegStatusComplete)) {
		return "", nil
	}
	if !evidence.LedgerHasVisualIntent(ev) {
		return "", nil
	}
	if evidence.LedgerHasSurfaceSnapshot(ev) {
		return "", nil
	}
	offenders = make([]string, 0)
	for handle, rec := range ev.Handles {
		if evidence.RecordShape(rec) == evidence.ShapeVisual {
			offenders = append(offenders, handle)
		}
	}
	sort.Strings(offenders)
	return policycode.SurfaceClaimUngrounded.String(), offenders
}

// PrependHandleTag prefixes captured tool output with its evidence handle tag.
func PrependHandleTag(content, handle string) string {
	handle = strings.TrimSpace(handle)
	if handle == "" {
		return content
	}
	tag := "[" + handle + "]"
	if content == "" {
		return tag
	}
	return tag + "\n" + content
}

// resolveWorkerFindingCitations returns one resolution per finding, at the
// finding's index, so callers can write corrections back by position.
func resolveWorkerFindingCitations(
	roots evidence.CitationRoots,
	findings []WorkerFindingInput,
	ev evidence.Ledger,
) (resolved []evidence.Resolution, unverifiable, surveyAdvisories, surfaceUngrounded, pageMeasure []string) {
	roots = ev.WithOwnFolders(roots)
	resolved = make([]evidence.Resolution, len(findings))
	seen := map[string]struct{}{}
	surveySeen := map[string]struct{}{}
	surfaceSeen := map[string]struct{}{}
	measureSeen := map[string]struct{}{}
	for i, finding := range findings {
		path := strings.TrimSpace(finding.Path)
		handle := strings.TrimSpace(finding.Evidence)
		if path == "" && handle == "" {
			resolved[i] = evidence.Resolution{Verdict: evidence.VerdictUnverifiable}
			continue
		}
		line := finding.Line
		excerpt := strings.TrimSpace(finding.Excerpt)
		if handle == "" && path != "" && line <= 0 && excerpt == "" {
			outcome := classifyBarePath(roots, finding, ev, path)
			switch outcome.class {
			case closeoutCitationGrounded:
				resolved[i] = outcome.resolution
			case closeoutCitationSurvey:
				addOffender(&surveyAdvisories, surveySeen, path)
				resolved[i] = evidence.Resolution{Path: path, Verdict: evidence.VerdictTraced}
			default:
				addOffender(&unverifiable, seen, path)
				resolved[i] = evidence.Resolution{Path: path, Verdict: evidence.VerdictUnverifiable}
			}
			continue
		}
		// Bare handles still require ledger membership.
		if line <= 0 && excerpt == "" {
			res, found := resolveBareHandleCitation(roots, ev, handle, path)
			resolved[i] = res
			if !found {
				addOffender(&unverifiable, seen, FormatResolutionOffender(res, finding))
			} else if citationResolvesToSurveyRecord(roots, finding, ev) {
				addOffender(&surveyAdvisories, surveySeen, handle)
			}
			continue
		}
		// Authored visual intent cannot ground runtime observations.
		if citationResolvesToVisualIntent(finding, ev) {
			token := handle
			if token == "" {
				token = path
			}
			addOffender(&surfaceUngrounded, surfaceSeen, token)
			resolved[i] = evidence.Resolution{Handle: handle, Path: path, Line: line, Excerpt: excerpt, Verdict: evidence.VerdictUnverifiable}
			continue
		}
		res := resolveWorkerFindingCitation(roots, finding, ev)
		resolved[i] = res
		if res.Verdict.Grounded() {
			// Page measurements require captured text.
			if res.Verdict == evidence.VerdictTraced && isPageMeasureUngrounded(finding, ev, excerpt) {
				token := handle
				if token == "" {
					token = FormatResolutionOffender(res, finding)
				}
				addOffender(&pageMeasure, measureSeen, token)
			}
			continue
		}
		// Survey-grade citations are advisory.
		if citationResolvesToSurveyRecord(roots, finding, ev) {
			addOffender(&surveyAdvisories, surveySeen, FormatResolutionOffender(res, finding))
			continue
		}
		// Surface measurements require geometry evidence.
		if isPageMeasureUngrounded(finding, ev, excerpt) {
			token := handle
			if token == "" {
				token = FormatResolutionOffender(res, finding)
			}
			addOffender(&pageMeasure, measureSeen, token)
			continue
		}
		addOffender(&unverifiable, seen, FormatResolutionOffender(res, finding))
	}
	return resolved, unverifiable, surveyAdvisories, surfaceUngrounded, pageMeasure
}

var (
	pageMeasureUnitRE      = regexp.MustCompile(`(?i)\b\d+(?:\.\d+)?(?:\s*%|in\b|\s*(?:px|rem|em|vh|vw|vmin|vmax|pt|cm|mm)\b)`)
	pageMeasurePropertyRE  = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_-])(?:width|height|top|left|right|bottom|rect|bounding|margin(?:-[a-z]+)?|padding(?:-[a-z]+)?|gap|font-?size|line-?height|font-?weight|font-?family|color|background(?:-?color)?|border(?:-[a-z]+)?|opacity|z-?index|display|position|overflow|visibility|flex|grid|transform|box-?shadow|border-?radius|scroll(?:width|height|top|left)|client(?:width|height)|offset(?:width|height|top|left))["']?\s*[:=]`)
	pageMeasureFuncColorRE = regexp.MustCompile(`(?i)\b(?:rgba?|hsla?)\s*\(`)
	pageMeasureHexColorRE  = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_-])#([0-9a-f]{3,8})\b`)
)

func hasPageMeasureColor(excerpt string) bool {
	if pageMeasureFuncColorRE.MatchString(excerpt) {
		return true
	}
	for _, match := range pageMeasureHexColorRE.FindAllStringSubmatch(excerpt, -1) {
		hex := match[1]
		switch len(hex) {
		case 6, 8:
			return true
		case 3, 4:
			for i := 0; i < len(hex); i++ {
				if (hex[i] >= 'a' && hex[i] <= 'f') || (hex[i] >= 'A' && hex[i] <= 'F') {
					return true
				}
			}
		}
	}
	return false
}

func looksLikePageMeasureClaim(excerpt string) bool {
	return pageMeasureUnitRE.MatchString(excerpt) ||
		pageMeasurePropertyRE.MatchString(excerpt) ||
		hasPageMeasureColor(excerpt)
}

// isPageMeasureUngrounded reports a size or style claim cited against a page
// capture that the capture does not contain. Ordinary text or non-page surface
// snapshots (such as terminal captures) fall through to the ordinary refusal.
func isPageMeasureUngrounded(finding WorkerFindingInput, ev evidence.Ledger, excerpt string) bool {
	excerpt = strings.TrimSpace(excerpt)
	if excerpt == "" || !looksLikePageMeasureClaim(excerpt) {
		return false
	}
	rec, ok := resolveCitedRecord(finding, ev)
	if !ok || evidence.RecordShape(rec) != evidence.ShapeSurfaceSnapshot || rec.Surface != evidence.SurfaceDOM {
		return false
	}
	if ok, _ := evidence.VerifyRecord(rec, evidence.Claim{Excerpt: excerpt}); ok {
		return false
	}
	return true
}

func resolveCitedRecord(finding WorkerFindingInput, ev evidence.Ledger) (evidence.Record, bool) {
	if handle := strings.TrimSpace(finding.Evidence); handle != "" {
		return evidence.ResolveHandle(ev, handle)
	}
	return evidence.Record{}, false
}

// resolveCloseoutFindingCitations separates missing and unverifiable citations.
func resolveCloseoutFindingCitations(
	roots evidence.CitationRoots,
	findings []WorkerFindingInput,
	ev evidence.Ledger,
) (resolved []evidence.Resolution, notObserved, unverifiable, surveyAdvisories []string) {
	return sortCloseoutFindingOutcomes(findings, func(finding WorkerFindingInput) closeoutFindingOutcome {
		return classifyCloseoutFinding(roots, finding, ev)
	})
}

// sortCloseoutFindingOutcomes files each finding's offender under its class.
// Grounded and empty citations add nothing; every other class, including one
// nothing set, is an offender.
func sortCloseoutFindingOutcomes(
	findings []WorkerFindingInput,
	classify func(WorkerFindingInput) closeoutFindingOutcome,
) (resolved []evidence.Resolution, notObserved, unverifiable, surveyAdvisories []string) {
	seenNotObserved := map[string]struct{}{}
	seenUnverifiable := map[string]struct{}{}
	surveySeen := map[string]struct{}{}
	for _, finding := range findings {
		outcome := classify(finding)
		if outcome.resolved {
			resolved = append(resolved, outcome.resolution)
		}
		switch outcome.class {
		case closeoutCitationSurvey:
			addOffender(&surveyAdvisories, surveySeen, outcome.offender)
		case closeoutCitationNotObserved:
			addOffender(&notObserved, seenNotObserved, outcome.offender)
		case closeoutCitationGrounded, closeoutCitationEmpty:
		default:
			offender := outcome.offender
			if offender == "" {
				offender = formatFindingOffender(finding)
			}
			addOffender(&unverifiable, seenUnverifiable, offender)
		}
	}
	return resolved, notObserved, unverifiable, surveyAdvisories
}

// citationWasObserved checks handle and path membership in the ledger.
func citationWasObserved(roots evidence.CitationRoots, finding WorkerFindingInput, ev evidence.Ledger) bool {
	if handle := strings.TrimSpace(finding.Evidence); handle != "" {
		if _, ok := evidence.ResolveHandle(ev, handle); ok {
			return true
		}
	}
	path := strings.TrimSpace(finding.Path)
	if path == "" {
		return false
	}
	if p, _, ok := evidence.SplitPathLineToken(path); ok {
		path = p
	}
	return evidence.LedgerPathKey(roots, path, ev.ByPath) != ""
}

// citationResolvesToSurveyRecord checks the captured survey flag.
func citationResolvesToSurveyRecord(roots evidence.CitationRoots, finding WorkerFindingInput, ev evidence.Ledger) bool {
	if handle := strings.TrimSpace(finding.Evidence); handle != "" {
		if rec, ok := evidence.ResolveHandle(ev, handle); ok && rec.Survey {
			return true
		}
	}
	path := strings.TrimSpace(finding.Path)
	if path == "" {
		return false
	}
	if p, _, ok := evidence.SplitPathLineToken(path); ok {
		path = p
	}
	for _, handle := range ev.ByPath[evidence.LedgerPathKey(roots, path, ev.ByPath)] {
		if rec, ok := evidence.ResolveHandle(ev, handle); ok && rec.Survey {
			return true
		}
	}
	return false
}

// citationResolvesToVisualIntent checks the captured shape.
func citationResolvesToVisualIntent(finding WorkerFindingInput, ev evidence.Ledger) bool {
	return evidence.CitationResolvesToVisualIntent(finding.Evidence, ev)
}

// resolveWorkerFindingCitation permits a unique ledger match after exact resolution.
func resolveWorkerFindingCitation(
	roots evidence.CitationRoots,
	finding WorkerFindingInput,
	ev evidence.Ledger,
) evidence.Resolution {
	res := resolveCitationAsNamed(roots, finding, ev)
	if res.Verdict.Grounded() {
		return res
	}
	if quoted, ok := observationOfQuotedPlace(roots, finding, ev); ok {
		return quoted
	}
	if same, ok := observationOfSameContent(roots, finding, ev); ok {
		return same
	}
	if written, ok := linesOfOwnWrite(roots, finding, ev); ok {
		return written
	}
	return res
}

func resolveCitationAsNamed(
	roots evidence.CitationRoots,
	finding WorkerFindingInput,
	ev evidence.Ledger,
) evidence.Resolution {
	res := resolveWorkerFindingCitationExact(roots, finding, ev)
	if _, known := evidence.ResolveHandle(ev, finding.Evidence); !known && res.Verdict == evidence.VerdictUnverifiable {
		res = bindLooseCitation(roots, finding, ev, res)
	}
	if finding.EndLine > 0 {
		res = applyCitationRange(finding, ev, res)
	}
	return countedCoordinate(finding, ev, res)
}

// observationOfQuotedPlace finds the record that holds a quoted place when the
// citation names a different one. Path, line and quotation identify the place
// without the handle, so the record that showed exactly that text there is the
// source. A quotation found on another line does not count, and neither does a
// named record that showed this line itself: the quotation contradicts it.
func observationOfQuotedPlace(roots evidence.CitationRoots, finding WorkerFindingInput, ev evidence.Ledger) (evidence.Resolution, bool) {
	named, known := evidence.ResolveHandle(ev, finding.Evidence)
	if !known || finding.Line <= 0 || strings.TrimSpace(finding.Path) == "" || strings.TrimSpace(finding.Excerpt) == "" {
		return evidence.Resolution{}, false
	}
	finding.Evidence = ""
	res := resolveCitationAsNamed(roots, finding, ev)
	rec, ok := evidence.ResolveHandle(ev, res.Handle)
	if res.Excerpt != "" {
		finding.Excerpt = res.Excerpt
	}
	if !ok || rec.Survey || res.Verdict != evidence.VerdictMatched || res.LineCorrectedFrom != 0 || !holdsQuotation(rec, res.Path, finding) {
		return evidence.Resolution{}, false
	}
	if named.PrimaryLedgerPath() == rec.PrimaryLedgerPath() && evidence.LineInRanges(finding.Line, named.LineRanges) {
		return evidence.Resolution{}, false
	}
	res.Verdict = evidence.VerdictBound
	return res, true
}

// holdsQuotation reports whether rec showed the quotation where the finding
// places it: at its line, or beginning inside its range.
func holdsQuotation(rec evidence.Record, path string, finding WorkerFindingInput) bool {
	if evidence.HoldsTextAt(rec, path, finding.Line, finding.Excerpt) {
		return true
	}
	return slices.ContainsFunc(evidence.ExcerptAnchors(rec, path, finding.Excerpt), func(anchor int) bool {
		return anchor > finding.Line && anchor <= finding.EndLine
	})
}

func resolveWorkerFindingCitationExact(
	roots evidence.CitationRoots,
	finding WorkerFindingInput,
	ev evidence.Ledger,
) evidence.Resolution {
	path := strings.TrimSpace(finding.Path)
	handle := strings.TrimSpace(finding.Evidence)
	line := finding.Line
	excerpt := strings.TrimSpace(finding.Excerpt)

	if _, known := evidence.ResolveHandle(ev, handle); known {
		if line <= 0 && excerpt == "" {
			res, _ := resolveBareHandleCitation(roots, ev, handle, path)
			return res
		}
		return evidence.ResolveObservation(roots, ev, handle, evidence.Triple{Path: path, Line: line, Excerpt: excerpt})
	}
	if path != "" {
		res := evidence.Resolve(roots, evidence.Triple{
			Path: path, Line: line, Excerpt: excerpt,
		}, ev, handle)
		// Survey records may verify excerpts against the working tree.
		if res.Verdict == evidence.VerdictUnverifiable &&
			HostVerifyFindingAgainstTree(roots, path, line, excerpt) {
			res.Verdict = evidence.VerdictMatched
		}
		return res
	}
	return evidence.Resolution{
		Handle:  handle,
		Line:    line,
		Excerpt: excerpt,
		Verdict: evidence.VerdictUnverifiable,
	}
}

// resolveBareHandleCitation checks direct handle membership and any supplied path.
func resolveBareHandleCitation(roots evidence.CitationRoots, ev evidence.Ledger, handle, path string) (evidence.Resolution, bool) {
	rec, ok := evidence.ResolveHandle(ev, handle)
	if !ok {
		return evidence.Resolution{Handle: handle, Path: path, Verdict: evidence.VerdictUnverifiable}, false
	}
	resolvedPath := rec.PrimaryLedgerPath()
	if path != "" {
		matched := evidence.ObservationPathKey(roots, ev, rec, path)
		if matched == "" {
			return evidence.Resolution{Handle: handle, Path: evidence.NormalizeResolvePath(roots, path), Verdict: evidence.VerdictUnverifiable}, false
		}
		resolvedPath = matched
	}
	return evidence.Resolution{
		Handle:  handle,
		Path:    resolvedPath,
		Verdict: evidence.VerdictTraced,
	}, true
}

// offenderCitedHandle returns the handle supplied by the citation. A path-only
// citation (finding.Path set without finding.Evidence) stays path-only even if
// resolution tentatively matched a record before rejecting the coordinate.
func offenderCitedHandle(res evidence.Resolution, finding WorkerFindingInput) string {
	if handle := strings.TrimSpace(finding.Evidence); handle != "" {
		return handle
	}
	if strings.TrimSpace(finding.Path) != "" {
		return ""
	}
	return strings.TrimSpace(res.Handle)
}

// FormatResolutionOffender renders a resolved citation for reject/audit tokens.
func FormatResolutionOffender(res evidence.Resolution, finding WorkerFindingInput) string {
	handle := offenderCitedHandle(res, finding)
	path := strings.TrimSpace(res.Path)
	if res.EndLine > 0 {
		if path == "" {
			path = strings.TrimSpace(finding.Path)
		}
		return formatRangeOffender(path, handle, res.Line, res.EndLine, res.Excerpt)
	}
	if path != "" {
		return formatCitationOffender(handle, path, res.Line, 0, res.Excerpt)
	}
	if handle != "" && strings.TrimSpace(finding.Evidence) == "" {
		finding.Evidence = handle
	}
	if formatted := formatFindingOffender(finding); formatted != "" {
		return formatted
	}
	return formatCitationOffender(handle, "", res.Line, 0, res.Excerpt)
}

func formatFindingOffender(f WorkerFindingInput) string {
	path := strings.TrimSpace(f.Path)
	handle := strings.TrimSpace(f.Evidence)
	if f.EndLine > 0 {
		return formatRangeOffender(path, handle, f.Line, f.EndLine, f.Excerpt)
	}
	return formatCitationOffender(handle, path, f.Line, 0, f.Excerpt)
}

func formatCitationOffender(handle, path string, line, endLine int, excerpt string) string {
	if endLine > 0 {
		return formatRangeOffender(path, handle, line, endLine, excerpt)
	}
	subject := formatOffenderSubject(handle, path)
	excerpt = strings.TrimSpace(excerpt)
	if line > 0 && excerpt != "" {
		return fmt.Sprintf("%s:%d (%q)", subject, line, excerpt)
	}
	if line > 0 {
		return fmt.Sprintf("%s:%d", subject, line)
	}
	if excerpt != "" {
		return fmt.Sprintf("%s (%q)", subject, excerpt)
	}
	return subject
}

func citedURLHandleOffenders(urls []string, ev evidence.Ledger) []string {
	var offenders []string
	seen := map[string]struct{}{}
	for _, url := range urls {
		url = strings.TrimSpace(url)
		if url == "" {
			continue
		}
		if ev.URLSeen(url) {
			continue
		}
		addOffender(&offenders, seen, url)
	}
	return offenders
}

// GroundingHintData maps offenders and observed evidence to bounded hint template vars.
func GroundingHintData(offenders []string, ev evidence.Ledger) map[string]any {
	data := OffenderHintData(offenders)
	handleReport := FormatOffenderReport(groundingHintHandles(offenders, ev))
	data["observed_handles_sample"] = handleReport.Sample
	data["observed_handles_omitted"] = handleReport.Omitted
	pathReport := FormatOffenderReport(evidence.ObservedPathsSorted(ev))
	data["observed_paths_count"] = pathReport.Count
	data["observed_paths_sample"] = pathReport.Sample
	data["observed_paths_omitted"] = pathReport.Omitted
	urlReport := FormatOffenderReport(evidence.ObservedURLsSorted(ev))
	data["observed_urls_count"] = urlReport.Count
	data["observed_urls_sample"] = urlReport.Sample
	data["observed_urls_omitted"] = urlReport.Omitted
	return data
}

// OffenderHintData maps full offender tokens to bounded hint template vars.
func OffenderHintData(offenders []string) map[string]any {
	report := FormatOffenderReport(offenders)
	return map[string]any{
		"offender_count":         report.Count,
		"offenders_sample":       report.Sample,
		"offenders_omitted":      report.Omitted,
		offenderIdentityKeyField: offenderIdentityKey(offenders),
	}
}

// ResolvedFinding is a handle-resolved finding.
type ResolvedFinding struct {
	Handle  string
	Path    string
	Line    int
	EndLine int
	Excerpt string
	Verdict evidence.Verdict
	Note    string
}

// ResolveFindingsForWire maps typed findings to host provenance.
func ResolveFindingsForWire(
	roots evidence.CitationRoots,
	ev evidence.Ledger,
	findings []WorkerFindingInput,
	notes []string,
) []ResolvedFinding {
	roots = ev.WithOwnFolders(roots)
	var out []ResolvedFinding
	for i, finding := range findings {
		note := ""
		if i < len(notes) {
			note = strings.TrimSpace(notes[i])
		}
		path := strings.TrimSpace(finding.Path)
		handle := strings.TrimSpace(finding.Evidence)
		if path == "" && handle == "" && note == "" {
			continue
		}
		line := finding.Line
		excerpt := strings.TrimSpace(finding.Excerpt)
		if handle == "" && path != "" && line <= 0 && excerpt == "" {
			continue
		}
		res := resolveWorkerFindingCitation(roots, finding, ev)
		if !res.Verdict.Grounded() {
			continue
		}
		out = append(out, ResolvedFinding{
			Handle:  res.Handle,
			Path:    res.Path,
			Line:    res.Line,
			EndLine: res.EndLine,
			Excerpt: res.Excerpt,
			Verdict: res.Verdict,
			Note:    note,
		})
	}
	return out
}
