package guidance

import (
	"strings"

	"github.com/lycaon/lycaon/internal/citationmd"
	"github.com/lycaon/lycaon/internal/evidence"
)

// CitationOutcome is the resolver's decision for one occurrence.
type CitationOutcome string

const (
	// CitationGrounded means the source was observed and the coordinates are
	// supported. It does not prove the surrounding prose.
	CitationGrounded CitationOutcome = "grounded"
	// CitationSurvey is a survey-grade record, valid for existence only.
	CitationSurvey CitationOutcome = "survey"
	// CitationNotObserved means nothing in the ledger matches.
	CitationNotObserved CitationOutcome = "not_observed"
	// CitationUnverifiable means the source was observed but does not support
	// the coordinates, or more than one record matches.
	CitationUnverifiable CitationOutcome = "unverifiable"
	// ArtifactPresentable and ArtifactNotPresentable decide an artifact directive.
	ArtifactPresentable    CitationOutcome = "artifact_presentable"
	ArtifactNotPresentable CitationOutcome = "artifact_not_presentable"
	// DirectiveParsed marks a directive or a reader address, with nothing to resolve
	// here. A repair directive's validity depends on the retained draft.
	DirectiveParsed CitationOutcome = "directive"
)

// OccurrenceResolution is one occurrence's outcome. OccurrenceIndex is the
// occurrence's stable index in the draft. Code is set on a rejected citation.
type OccurrenceResolution struct {
	OccurrenceIndex int
	Kind            citationmd.NodeKind
	Outcome         CitationOutcome
	Code            string
	Offender        string
	Resolution      evidence.Resolution
	// ObservedURL is the URL a web link matched in the ledger.
	ObservedURL string
	// ArtifactID is the canonical presentable artifact ID resolved by a
	// KindArtifact directive or a joined call+artifact citation.
	ArtifactID string
}

// Rejected reports whether this occurrence fails supplied-reference validation.
func (r OccurrenceResolution) Rejected() bool {
	switch r.Outcome {
	case CitationNotObserved, CitationUnverifiable, ArtifactNotPresentable:
		return true
	default:
		return false
	}
}

// DraftCitationResolution holds an outcome for every occurrence, in order, and
// the parse issues that also block acceptance.
type DraftCitationResolution struct {
	Occurrences []OccurrenceResolution
	Issues      []citationmd.Issue
}

// Rejected lists the occurrences that failed validation.
func (r DraftCitationResolution) Rejected() []OccurrenceResolution {
	var out []OccurrenceResolution
	for _, occurrence := range r.Occurrences {
		if occurrence.Rejected() {
			out = append(out, occurrence)
		}
	}
	return out
}

// ResolveDraftCitations validates every occurrence of a draft, not its
// deduplicated metadata. presentable lists the artifacts this turn may present.
// ev must be loaded evidence: a caller fails on a ledger read error before calling,
// because an empty ledger here means nothing was observed.
func ResolveDraftCitations(
	roots evidence.CitationRoots,
	surfaceID string,
	draft CloseoutDraft,
	ev CloseoutEvidence,
	presentable []string,
) DraftCitationResolution {
	handleCode, urlCode := closeoutCitationRejectCodes(surfaceID)
	unverifiableCode := closeoutCitationUnverifiableCode(surfaceID)
	out := DraftCitationResolution{Issues: draft.Issues, Occurrences: make([]OccurrenceResolution, 0, len(draft.Occurrences))}
	for _, occurrence := range draft.Occurrences {
		result := OccurrenceResolution{OccurrenceIndex: occurrence.Index, Kind: occurrence.Kind, Outcome: DirectiveParsed}
		switch occurrence.Kind {
		case citationmd.KindCitation, citationmd.KindWorkspaceLink:
			result = resolveDraftCitation(roots, occurrence, ev.Ledger, presentable, handleCode, unverifiableCode)
			// The ledger moved since the parse: this is code again, not a defect.
			if occurrence.InlineCode && result.Rejected() {
				result = OccurrenceResolution{OccurrenceIndex: occurrence.Index, Kind: occurrence.Kind, Outcome: DirectiveParsed}
			}
		case citationmd.KindWebLink:
			result.Outcome = CitationGrounded
			observed := observedWebURL(*occurrence.Link, ev.Ledger)
			result.ObservedURL = observed
			if observed == "" {
				result.Outcome, result.Code, result.Offender = CitationNotObserved, urlCode, occurrence.Link.Destination
			}
		case citationmd.KindArtifact:
			result.Outcome, result.Code = ArtifactNotPresentable, handleCode
			result.Offender = occurrence.Artifact
			if canonical := canonicalPresentableID(occurrence.Artifact, presentable); canonical != "" {
				result.Outcome, result.Code, result.Offender = ArtifactPresentable, "", ""
				result.ArtifactID = canonical
				if handle := observedArtifactHandle(canonical, ev.Ledger); handle != "" {
					result.Resolution = evidence.Resolution{Handle: handle, Verdict: evidence.VerdictTraced}
				}
			}
		case citationmd.KindRepair, citationmd.KindReaderAddress:
		}
		out.Occurrences = append(out.Occurrences, result)
	}
	return out
}

// observedArtifactHandle resolves a presentable artifact directive to the
// newest non-gate ledger record whose typed artifact ID names it.
func observedArtifactHandle(artifactID string, ev evidence.Ledger) string {
	artifactID = strings.ToLower(strings.TrimSpace(artifactID))
	if artifactID == "" {
		return ""
	}
	handles := evidence.HandlesSorted(ev)
	for i := len(handles) - 1; i >= 0; i-- {
		handle := handles[i]
		rec, ok := ev.Handles[handle]
		if !ok || rec.IsGate() {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(rec.ArtifactID), artifactID) {
			return handle
		}
	}
	return ""
}

// observedWebURL finds the observed URL a link names, or "". A schemeless `www.`
// link matches at either scheme, since it names neither.
func observedWebURL(link citationmd.Link, ev evidence.Ledger) string {
	destination := strings.TrimSpace(link.Destination)
	if ev.URLSeen(destination) {
		return destination
	}
	if rest, ok := strings.CutPrefix(destination, "http://"); ok && strings.HasPrefix(strings.ToLower(link.Label), "www.") {
		if observed := "https://" + rest; ev.URLSeen(observed) {
			return observed
		}
	}
	return ""
}

func resolveDraftCitation(roots evidence.CitationRoots, occurrence DraftOccurrence, ev evidence.Ledger, presentable []string, handleCode, unverifiableCode string) OccurrenceResolution {
	c := occurrence.Citation
	if c != nil && c.ArtifactRef {
		return resolveJoinedArtifactCitation(occurrence, ev, presentable, handleCode, unverifiableCode)
	}
	finding := WorkerFindingInput{Evidence: c.Handle, Path: c.Path, Line: c.Line, EndLine: c.EndLine, Excerpt: c.Excerpt}
	result := OccurrenceResolution{OccurrenceIndex: occurrence.Index, Kind: occurrence.Kind}
	classify := classifyDraftFinding
	if occurrence.Kind == citationmd.KindWorkspaceLink {
		classify = classifyDraftExactPath
	}
	return draftCitationResolution(result, classify(roots, finding, ev), occurrence.Token, handleCode, unverifiableCode)
}

type artifactMatchKind int

const (
	artifactMatchNone artifactMatchKind = iota
	artifactMatchExact
	artifactMatchUniquePrefix
	artifactMatchAmbiguous
)

func resolveJoinedArtifactCitation(
	occurrence DraftOccurrence,
	ev evidence.Ledger,
	presentable []string,
	handleCode, unverifiableCode string,
) OccurrenceResolution {
	c := occurrence.Citation
	result := OccurrenceResolution{
		OccurrenceIndex: occurrence.Index,
		Kind:            occurrence.Kind,
		Offender:        occurrence.Token,
	}
	rec, ok := evidence.ResolveHandle(ev, c.Handle)
	if !ok || rec.IsGate() {
		result.Outcome, result.Code = CitationNotObserved, handleCode
		return result
	}
	products := callArtifactIDs(ev, rec)
	if len(products) == 0 {
		result.Outcome, result.Code = CitationNotObserved, handleCode
		return result
	}
	matched, kind := matchCallArtifact(c.Artifact, products, presentable)
	switch kind {
	case artifactMatchExact, artifactMatchUniquePrefix:
		result.Outcome = CitationGrounded
		result.Offender = ""
		result.Resolution = evidence.Resolution{Handle: rec.Handle, Verdict: evidence.VerdictTraced}
		if canonical := canonicalPresentableID(matched, presentable); canonical != "" {
			result.ArtifactID = canonical
		}
		return result
	case artifactMatchAmbiguous:
		result.Outcome, result.Code = CitationUnverifiable, unverifiableCode
		return result
	default:
		result.Outcome, result.Code = CitationNotObserved, handleCode
		return result
	}
}

// callArtifactIDs returns the distinct non-empty artifact IDs recorded on rec
// or on any non-gate record whose Origin.Handle names rec.Handle.
func callArtifactIDs(ev evidence.Ledger, rec evidence.Record) []string {
	var out []string
	seen := map[string]bool{}
	add := func(id string) {
		id = strings.TrimSpace(id)
		key := strings.ToLower(id)
		if id != "" && !seen[key] {
			seen[key] = true
			out = append(out, id)
		}
	}
	add(rec.ArtifactID)
	for _, handle := range evidence.HandlesSorted(ev) {
		other, ok := ev.Handles[handle]
		if !ok || other.IsGate() {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(other.Origin.Handle), rec.Handle) {
			add(other.ArtifactID)
		}
	}
	return out
}

func matchCallArtifact(wanted string, products, presentable []string) (string, artifactMatchKind) {
	wanted = strings.TrimSpace(wanted)
	if wanted == "" {
		if len(products) == 1 {
			return products[0], artifactMatchExact
		}
		return "", artifactMatchAmbiguous
	}
	for _, prod := range products {
		if strings.EqualFold(prod, wanted) {
			return prod, artifactMatchExact
		}
	}
	lowerWanted := strings.ToLower(wanted)
	var matches []string
	for _, prod := range products {
		if strings.HasPrefix(strings.ToLower(prod), lowerWanted) {
			matches = append(matches, prod)
		}
	}
	if len(matches) == 0 {
		return "", artifactMatchNone
	}
	if len(matches) > 1 {
		return "", artifactMatchAmbiguous
	}
	matched := matches[0]
	// When the matched product is a presentable picture, a shortened id counts
	// only when exactly one presentable picture of the chat fits it.
	if canonicalPresentableID(matched, presentable) != "" && countPresentablePrefixMatches(lowerWanted, presentable) != 1 {
		return "", artifactMatchAmbiguous
	}
	return matched, artifactMatchUniquePrefix
}

func canonicalPresentableID(id string, presentable []string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return ""
	}
	for _, p := range presentable {
		if trimmed := strings.TrimSpace(p); strings.EqualFold(trimmed, id) {
			return trimmed
		}
	}
	return ""
}

func countPresentablePrefixMatches(lowerPrefix string, presentable []string) int {
	seen := map[string]bool{}
	count := 0
	for _, p := range presentable {
		key := strings.ToLower(strings.TrimSpace(p))
		if key != "" && !seen[key] && strings.HasPrefix(key, lowerPrefix) {
			seen[key] = true
			count++
		}
	}
	return count
}

// draftCitationResolution maps a citation class to the draft outcome. Only the
// grounded and survey classes are accepted. Unverifiable, an empty citation, the
// unset class and any class without a case here are refused as unverifiable.
func draftCitationResolution(result OccurrenceResolution, outcome closeoutFindingOutcome, token, handleCode, unverifiableCode string) OccurrenceResolution {
	result.Resolution, result.Offender = outcome.resolution, outcome.offender
	switch outcome.class {
	case closeoutCitationGrounded:
		result.Outcome = CitationGrounded
		result.Offender = ""
	case closeoutCitationSurvey:
		result.Outcome = CitationSurvey
		result.Offender = ""
	case closeoutCitationNotObserved:
		result.Outcome, result.Code = CitationNotObserved, handleCode
	default:
		result.Outcome, result.Code = CitationUnverifiable, unverifiableCode
		if result.Offender == "" {
			result.Offender = token
		}
	}
	return result
}

// classifyDraftCoordinate validates a coordinate against what the record observed.
// One line is a one-line range, so dropping the end line cannot skip the check. A
// record with no line facts for the location supports no coordinate.
func classifyDraftCoordinate(roots evidence.CitationRoots, finding WorkerFindingInput, ev evidence.Ledger) closeoutFindingOutcome {
	single := finding.EndLine == 0
	if single {
		finding.EndLine = finding.Line
	}
	outcome := classifyCloseoutFinding(roots, finding, ev)
	if single && outcome.resolution.EndLine == outcome.resolution.Line {
		outcome.resolution.EndLine = 0
	}
	return outcome
}

// classifyDraftFinding also takes a path written by its final segments, when one
// observed file ends that way.
func classifyDraftFinding(roots evidence.CitationRoots, finding WorkerFindingInput, ev evidence.Ledger) closeoutFindingOutcome {
	if finding.Evidence == "" && finding.Path != "" {
		resolved, candidates := resolveWrittenPath(roots, ev, finding.Path)
		if len(candidates) > 0 {
			return closeoutFindingOutcome{class: closeoutCitationUnverifiable, offender: formatFindingOffender(finding)}
		}
		finding.Path = resolved
	}
	return classifyDraftExactPath(roots, finding, ev)
}

// classifyDraftExactPath takes the path as written. A link stays what it says, since
// a kept link presents its own destination.
func classifyDraftExactPath(roots evidence.CitationRoots, finding WorkerFindingInput, ev evidence.Ledger) closeoutFindingOutcome {
	if finding.Line > 0 {
		return classifyDraftCoordinate(roots, finding, ev)
	}
	return classifyCloseoutFinding(roots, finding, ev)
}
