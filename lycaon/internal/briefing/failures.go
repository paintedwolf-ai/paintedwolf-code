package briefing

import (
	"context"
	"errors"
	"fmt"
	"github.com/lycaon/lycaon/internal/projectroot"
	"strings"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/pkg/api"
)

// SectionFailureError pairs one section's typed failure with a safe bounded summary.
type SectionFailureError struct {
	SectionID string
	Stage     api.BriefingFailureStage
	Kind      api.BriefingFailureKind
	Summary   string
	Cause     error
}

func (e *SectionFailureError) Error() string {
	if e == nil {
		return ""
	}
	return e.PublicSummary()
}

func (e *SectionFailureError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// PublicSummary renders a safe bounded summary containing section ID, stage, and reason.
func (e *SectionFailureError) PublicSummary() string {
	if e == nil {
		return ""
	}
	section := strings.TrimSpace(e.SectionID)
	stage := strings.TrimSpace(string(e.Stage))
	summary := strings.TrimSpace(e.Summary)
	if summary == "" {
		summary = "generation failed"
	}
	switch {
	case section != "" && stage != "":
		return fmt.Sprintf("%s [%s]: %s", section, stage, summary)
	case section != "":
		return fmt.Sprintf("%s: %s", section, summary)
	case stage != "":
		return fmt.Sprintf("[%s]: %s", stage, summary)
	default:
		return summary
	}
}

func classifyParseError(sectionID string, parseErr error) *SectionFailureError {
	if errors.Is(parseErr, ErrNoText) {
		return &SectionFailureError{
			SectionID: sectionID,
			Stage:     api.BriefingFailureStageParse,
			Kind:      api.BriefingFailureKindEmptyOutput,
			Summary:   ErrNoText.Error(),
			Cause:     parseErr,
		}
	}
	return &SectionFailureError{
		SectionID: sectionID,
		Stage:     api.BriefingFailureStageParse,
		Kind:      api.BriefingFailureKindMalformedOutput,
		Summary:   "briefing output did not match section contract",
		Cause:     parseErr,
	}
}

func classifyGenerationError(sectionID string, genErr, callerErr error) *SectionFailureError {
	if genErr == nil {
		genErr = callerErr
	}
	cause := genErr
	var fallbackErr *llm.SummarizerFallbackError
	if errors.As(genErr, &fallbackErr) && fallbackErr.Selected != nil {
		cause = fallbackErr.Selected
	}

	var issue *projectroot.CoverageIssue
	if errors.As(cause, &issue) {
		return &SectionFailureError{SectionID: sectionID, Stage: api.BriefingFailureStageEvidenceReconciliation, Kind: api.BriefingFailureKindScreeningFailed, Summary: issue.Error(), Cause: genErr}
	}
	var evidenceWait *llm.ModelEvidenceWaitError
	if errors.As(cause, &evidenceWait) && evidenceWait.Stage == secretmatch.FaultStageManagedSecretStore {
		if errors.Is(evidenceWait.Err, context.DeadlineExceeded) || errors.Is(callerErr, context.DeadlineExceeded) {
			return &SectionFailureError{
				SectionID: sectionID,
				Stage:     api.BriefingFailureStageEvidenceReconciliation,
				Kind:      api.BriefingFailureKindDeadlineExceeded,
				Summary:   "credential evidence check timed out",
				Cause:     genErr,
			}
		}
		return &SectionFailureError{
			SectionID: sectionID,
			Stage:     api.BriefingFailureStageEvidenceReconciliation,
			Kind:      api.BriefingFailureKindCanceled,
			Summary:   "credential evidence check canceled",
			Cause:     genErr,
		}
	}

	var screenFault *llm.ModelRequestSecretScreenFaultError
	if errors.As(cause, &screenFault) {
		if screenFault.Stage == secretmatch.FaultStageManagedSecretStore {
			if errors.Is(screenFault.Err, context.DeadlineExceeded) || errors.Is(callerErr, context.DeadlineExceeded) {
				return &SectionFailureError{
					SectionID: sectionID,
					Stage:     api.BriefingFailureStageEvidenceReconciliation,
					Kind:      api.BriefingFailureKindDeadlineExceeded,
					Summary:   "credential evidence check timed out",
					Cause:     genErr,
				}
			}
			if errors.Is(screenFault.Err, context.Canceled) || errors.Is(callerErr, context.Canceled) {
				return &SectionFailureError{
					SectionID: sectionID,
					Stage:     api.BriefingFailureStageEvidenceReconciliation,
					Kind:      api.BriefingFailureKindCanceled,
					Summary:   "credential evidence check canceled",
					Cause:     genErr,
				}
			}
		}
		return &SectionFailureError{
			SectionID: sectionID,
			Stage:     api.BriefingFailureStageScreening,
			Kind:      api.BriefingFailureKindScreeningFailed,
			Summary:   "protected content screen failed",
			Cause:     genErr,
		}
	}

	if llm.SecretScreenBlocked(cause) {
		summary := "protected content screen failed"
		switch {
		case errors.Is(cause, llm.ErrModelRequestSecretWithheld):
			summary = "protected content withheld"
		case errors.Is(cause, llm.ErrModelRequestSecretUnanswered):
			summary = "protected content approval timed out"
		}
		return &SectionFailureError{
			SectionID: sectionID,
			Stage:     api.BriefingFailureStageScreening,
			Kind:      api.BriefingFailureKindScreeningFailed,
			Summary:   summary,
			Cause:     genErr,
		}
	}

	if errors.Is(cause, llm.ErrLiteBusy) {
		return &SectionFailureError{
			SectionID: sectionID,
			Stage:     api.BriefingFailureStageAdmission,
			Kind:      api.BriefingFailureKindSlotBusy,
			Summary:   "admission failed (utility slot busy)",
			Cause:     genErr,
		}
	}

	if llm.IsUnavailableUtilityError(cause) {
		return &SectionFailureError{
			SectionID: sectionID,
			Stage:     api.BriefingFailureStageAdmission,
			Kind:      api.BriefingFailureKindUnavailableGenerator,
			Summary:   "admission failed (utility model unavailable)",
			Cause:     genErr,
		}
	}

	if errors.Is(cause, context.DeadlineExceeded) || llm.UtilityBudgetExceeded(cause) || errors.Is(callerErr, context.DeadlineExceeded) {
		return &SectionFailureError{
			SectionID: sectionID,
			Stage:     api.BriefingFailureStageGeneration,
			Kind:      api.BriefingFailureKindDeadlineExceeded,
			Summary:   "generation deadline exceeded",
			Cause:     genErr,
		}
	}

	if errors.Is(cause, context.Canceled) || errors.Is(callerErr, context.Canceled) {
		return &SectionFailureError{
			SectionID: sectionID,
			Stage:     api.BriefingFailureStageGeneration,
			Kind:      api.BriefingFailureKindCanceled,
			Summary:   "generation canceled",
			Cause:     genErr,
		}
	}

	return &SectionFailureError{
		SectionID: sectionID,
		Stage:     api.BriefingFailureStageGeneration,
		Kind:      api.BriefingFailureKindProviderFailed,
		Summary:   "provider request failed",
		Cause:     genErr,
	}
}

func formatSectionFailures(failures []*SectionFailureError) string {
	parts := make([]string, 0, len(failures))
	for _, f := range failures {
		if f != nil {
			parts = append(parts, f.PublicSummary())
		}
	}
	return strings.Join(parts, "; ")
}

func attemptStageFailure(r resolved, code string, stage api.BriefingFailureStage, kind api.BriefingFailureKind, summary string) Failure {
	item := SectionFailureError{Stage: stage, Kind: kind, Summary: summary}
	if len(r.missing) == 0 {
		return Failure{Code: code, Message: item.PublicSummary()}
	}
	sections := make([]api.BriefingSectionFailure, 0, len(r.missing))
	text := make([]string, 0, len(r.missing))
	for _, idx := range r.missing {
		item.SectionID = r.request.Sections[idx].ID
		sections = append(sections, api.BriefingSectionFailure{SectionID: item.SectionID, Stage: stage, Kind: kind})
		text = append(text, item.PublicSummary())
	}
	return Failure{Code: code, Message: strings.Join(text, "; "), Sections: sections}
}
