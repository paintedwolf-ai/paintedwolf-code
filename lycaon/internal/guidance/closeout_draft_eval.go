package guidance

import (
	"github.com/lycaon/lycaon/internal/citationmd"
	"github.com/lycaon/lycaon/internal/evidence"
)

// EvaluateDraftCitations folds occurrence outcomes into the closeout verdict.
// Unobserved references report before unverifiable ones and URLs, as they always
// have; an artifact that cannot be presented is an unobserved reference.
func EvaluateDraftCitations(draft CloseoutDraft, resolved DraftCitationResolution) CloseoutGroundingEval {
	owners := make(map[int]string, len(draft.Occurrences))
	tokens := make(map[int]string, len(draft.Occurrences))
	for _, occurrence := range draft.Occurrences {
		tokens[occurrence.Index] = occurrence.Token
		if occurrence.Owner != DraftFieldSynthesis {
			owners[occurrence.Index] = occurrence.Owner + ": "
		}
	}
	var notObserved, unverifiable, urls, survey []string
	var handleCode, unverifiableCode, urlCode string
	var bound []evidence.Resolution
	seen := map[string]struct{}{}
	add := func(list *[]string, offender string) {
		if _, dup := seen[offender]; !dup {
			seen[offender] = struct{}{}
			*list = append(*list, offender)
		}
	}
	for _, outcome := range resolved.Occurrences {
		offender := owners[outcome.OccurrenceIndex] + outcome.Offender
		switch {
		case outcome.Outcome == CitationSurvey:
			add(&survey, owners[outcome.OccurrenceIndex]+tokens[outcome.OccurrenceIndex])
		case outcome.Outcome == CitationGrounded:
			bound = append(bound, outcome.Resolution)
		case outcome.Outcome == ArtifactNotPresentable:
			add(&notObserved, "artifact:"+outcome.Offender)
			handleCode = outcome.Code
		case outcome.Kind == citationmd.KindWebLink && outcome.Rejected():
			add(&urls, outcome.Offender)
			urlCode = outcome.Code
		case outcome.Outcome == CitationNotObserved:
			add(&notObserved, offender)
			handleCode = outcome.Code
		case outcome.Outcome == CitationUnverifiable:
			add(&unverifiable, offender)
			unverifiableCode = outcome.Code
		case outcome.Outcome == ArtifactPresentable:
			if outcome.Resolution.Handle != "" {
				bound = append(bound, outcome.Resolution)
			}
		case outcome.Outcome == DirectiveParsed:
		}
	}
	switch {
	case len(notObserved) > 0:
		return CloseoutGroundingEval{Code: handleCode, Offenders: notObserved, UnobservedHandles: append([]string(nil), notObserved...)}
	case len(unverifiable) > 0:
		return CloseoutGroundingEval{Code: unverifiableCode, Offenders: unverifiable, CitationUnverifiable: true}
	case len(urls) > 0:
		return CloseoutGroundingEval{Code: urlCode, Offenders: urls, UnobservedURLs: append([]string(nil), urls...)}
	}
	boundTokens := BindAdvisoryTokens(bound)
	return CloseoutGroundingEval{
		BindAdvisoryTokens:   boundTokens,
		BindAdvisoryCount:    len(boundTokens),
		SurveyAdvisoryTokens: survey,
		SurveyAdvisoryCount:  len(survey),
	}
}

// AcceptedDraftReferences keeps the references that passed validation, bounded
// like the draft's own metadata.
func AcceptedDraftReferences(draft CloseoutDraft, resolved DraftCitationResolution) ([]CoordinatorCitedEvidence, []string, []string) {
	outcomes := make(map[int]OccurrenceResolution, len(resolved.Occurrences))
	for _, outcome := range resolved.Occurrences {
		outcomes[outcome.OccurrenceIndex] = outcome
	}
	var cited []CoordinatorCitedEvidence
	var urls, artifacts []string
	for _, occurrence := range draft.Occurrences {
		outcome := outcomes[occurrence.Index]
		if outcome.Rejected() || occurrence.Owner != DraftFieldSynthesis {
			continue
		}
		switch occurrence.Kind {
		case citationmd.KindCitation, citationmd.KindWorkspaceLink:
			cited = append(cited, citedEvidenceFrom(*occurrence.Citation))
			if outcome.ArtifactID != "" {
				artifacts = append(artifacts, outcome.ArtifactID)
			}
		case citationmd.KindWebLink:
			urls = append(urls, occurrence.Link.Destination)
		case citationmd.KindArtifact:
			id := occurrence.Artifact
			if outcome.ArtifactID != "" {
				id = outcome.ArtifactID
			}
			artifacts = append(artifacts, id)
			if h := outcome.Resolution.Handle; h != "" {
				cited = append(cited, CoordinatorCitedEvidence{Evidence: h})
			}
		case citationmd.KindRepair, citationmd.KindReaderAddress:
		}
	}
	return normalizeCoordinatorCitedEvidence(cited, maxCoordinatorReportListItems),
		normalizeReportStringList(urls, maxCoordinatorReportListItems),
		normalizeReportStringList(artifacts, maxCoordinatorReportListItems)
}
