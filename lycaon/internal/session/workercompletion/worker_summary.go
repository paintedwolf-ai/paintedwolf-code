package workercompletion

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/jsonvalue"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// WorkerSummaryEvalInput binds a report to its worker evidence.
type WorkerSummaryEvalInput struct {
	AgentType     string
	MissingReport bool
	// SpendLimitReached marks a round fenced at the armed spend limit.
	SpendLimitReached bool
	MaxChars          int
	Report            WorkerCompletionReport
	ChildSessionID    string
	ChildMessages     []api.Message
	ProjectDir        string
	// BaseRevision is the worker leg's recorded Git base revision, if any.
	BaseRevision string
	// ProjectRoots are the session's folder roots for @label citation keys.
	ProjectRoots []projectroot.RootRef
	ActiveRootID string
	// Checkout holds those folders in the worker's own copy, if it has one.
	Checkout         []projectroot.RootRef
	WorkspaceChanges *WorkspaceChangeObservation
	WorkspaceCheck   WorkspaceChangeChecker
	Ledger           guidance.EvidenceLedgerReader
	// SessionLedger holds the observations of all rounds of the worker.
	SessionLedger guidance.EvidenceLedgerReader
	// CitedRoundObservations are observations of this round that the report listed
	// among earlier results.
	CitedRoundObservations []string
	// Hints is the loaded guidance registry. The audit reads evidence metadata
	// (UI label / check id) from it; nil falls back to a humanized code.
	Hints *guidance.HintConfig
	// Pipeline is required for blocking Decisions (worker.report_check EvaluateBlock).
	Pipeline *oar.GuardPipeline
	// Reach is what the worker's latest turn could call. Absent
	// evidence leaves every paintedwolf.can_* fact false.
	Reach toolreach.Request
}

func (in WorkerSummaryEvalInput) citationRoots() evidence.CitationRoots {
	return evidence.CitationRoots{ProjectDir: strings.TrimSpace(in.ProjectDir), Roots: in.ProjectRoots, ActiveRootID: strings.TrimSpace(in.ActiveRootID), Checkout: in.Checkout}
}

// WorkerSummaryEvalResult is the outcome of summary validation.
type WorkerSummaryEvalResult struct {
	Status     string
	Summary    string
	Report     WorkerCompletionReport
	HintCode   policycode.Code
	HintData   map[string]any
	HintCopy   map[string]string
	HintEffect oarcore.Effect
	Grounding  api.CitationGrounding
}

// workerSummaryObs is a blocking observation for worker.report_check.
type workerSummaryObs struct {
	Offenders                 []string
	NoProse                   bool
	MissingReport             bool
	SpendLimitReached         bool
	ActualChars               int
	MaxChars                  int
	NoSurveyEvidence          bool
	SurfaceClaimUngrounded    bool
	PageMeasureUngrounded     bool
	UnobservedCitedHandles    []string
	UnobservedCitationHandles []string
	// CitationFaults lists every refused citation under what the round observed there.
	CitationFaults      map[string][]string
	UnobservedCitedURLs []string
	NoArtifact          bool
	RejectDataCodes     []string // PutRejectData keys for render vars only
}

// EvaluateWorkerSummary validates worker completion report fields against child tool evidence.
func EvaluateWorkerSummary(ctx context.Context, in WorkerSummaryEvalInput) (WorkerSummaryEvalResult, error) {
	audit, err := newCitationGroundingAudit(ctx, in)
	if err != nil {
		return WorkerSummaryEvalResult{}, fmt.Errorf("load worker evidence ledger: %w", err)
	}
	report := in.Report
	report.Normalize()
	brief := strings.TrimSpace(report.Brief)
	missing := in.MissingReport || in.SpendLimitReached
	obs := workerSummaryObs{MissingReport: in.MissingReport && !in.SpendLimitReached, SpendLimitReached: in.SpendLimitReached, NoProse: brief == "" && !missing}
	switch {
	case obs.SpendLimitReached:
		obs.RejectDataCodes = append(obs.RejectDataCodes, policycode.WorkerSpendLimitReached.String())
	case obs.MissingReport:
		obs.RejectDataCodes = append(obs.RejectDataCodes, policycode.WorkerCompletionReportMissing.String())
	}
	if in.MaxChars > 0 && utf8.RuneCountInString(brief) > in.MaxChars {
		obs.ActualChars, obs.MaxChars = utf8.RuneCountInString(brief), in.MaxChars
		obs.RejectDataCodes = append(obs.RejectDataCodes, policycode.WorkerSummaryTooLong.String())
	}
	if obs.MissingReport {
		return decideWorkerSummary(ctx, in, &audit, brief, obs, report)
	}

	if prompts.AgentIsReadScout(in.AgentType) && strings.EqualFold(strings.TrimSpace(string(report.LegStatus)), string(api.CompletionLegStatusComplete)) {
		surveyed, err := surveyedInAnyRound(ctx, in, audit.ev)
		if err != nil {
			return WorkerSummaryEvalResult{}, err
		}
		if !audit.recordScoutSurveyCheck(surveyed) {
			obs.NoSurveyEvidence = true
			obs.RejectDataCodes = append(obs.RejectDataCodes, policycode.WorkerScoutNoSurveyEvidence.String())
		}
	}

	if code, offenders := guidance.EvaluateSurfaceClaimComplete(report.LegStatus, audit.ev); code != "" {
		obs.Offenders = append(obs.Offenders, offenders...)
		obs.SurfaceClaimUngrounded = true
		obs.RejectDataCodes = append(obs.RejectDataCodes, code)
	}

	roots := in.citationRoots()
	audit.recordCitedRoundObservations(in.CitedRoundObservations)
	audit.recordUnobservedLines(dropUnobservedLines(&report, roots, audit.ev))
	citationEval := guidance.EvaluateWorkerCitations(
		roots,
		workerReportCitations(report),
		report.CitedURLs,
		workerNarrativeInput(report),
		audit.ev,
	)
	if citationEval.Code != "" {
		if offenders, ok := audit.recordTypedCitationCheck(citationEval); !ok {
			obs.Offenders = append(obs.Offenders, offenders...)
			obs.RejectDataCodes = append(obs.RejectDataCodes, citationEval.Code)
			switch citationEval.Code {
			case policycode.SurfaceClaimUngrounded.String():
				obs.SurfaceClaimUngrounded = true
			case policycode.PageMeasureUngrounded.String():
				obs.PageMeasureUngrounded = true
			case policycode.WorkerUrlNotObserved.String():
				obs.UnobservedCitedURLs = append([]string(nil), offenders...)
			default:
				obs.UnobservedCitedHandles = append([]string(nil), offenders...)
				obs.UnobservedCitationHandles = ungroundedCitationHandles(citationEval.Resolutions)
				obs.CitationFaults = guidance.CitationFaults(roots, workerReportCitations(report), citationEval, audit.ev)
			}
		}
	}
	if len(citationEval.UnobservedURLs) > 0 && len(obs.UnobservedCitedURLs) == 0 {
		obs.UnobservedCitedURLs = append([]string(nil), citationEval.UnobservedURLs...)
	}
	if corrected := applyLineCorrections(&report, citationEval.Resolutions); corrected > 0 {
		audit.recordLineCorrections(corrected)
	}
	audit.recordFindingCitationVerdicts(citationEval)
	audit.recordTypedCitationChannels(report, citationEval)
	if citationEval.Code == "" {
		audit.recordBindAdvisories(citationEval)
		audit.recordSurveyAdvisories(citationEval)
		audit.recordProseDuplication(citationEval)
		audit.recordProseAdvisories(citationEval)
	}

	if prompts.AgentIsWebResearcher(in.AgentType) && len(report.CitedURLs) == 0 {
		audit.passVacuous("url_citations", "URL citations", "No URL citations in report")
	}

	if isImplementerAgent(in.AgentType) && !api.CompletionLegStatus(report.LegStatus).IsUnfinished() {
		proof := artifactUndetermined
		if in.WorkspaceChanges == nil || in.WorkspaceChanges.Err == nil {
			proof = implementerArtifact(ctx, in.ChildSessionID, in.ProjectDir, in.BaseRevision, in.ChildMessages, in.WorkspaceCheck, in.WorkspaceChanges)
		} else if !errors.Is(in.WorkspaceChanges.Err, ErrNoSettledObservation) {
			return WorkerSummaryEvalResult{}, fmt.Errorf("inspect worker changes: %w", in.WorkspaceChanges.Err)
		}
		if !audit.recordImplementerArtifactCheck(proof) {
			obs.NoArtifact = true
			obs.RejectDataCodes = append(obs.RejectDataCodes, policycode.WorkerSummaryNoArtifact.String())
		}
	}

	return decideWorkerSummary(ctx, in, &audit, brief, obs, report)
}

// surveyedInAnyRound reports whether the worker has read the project. A later round
// that only answers a question needs no new reading.
func surveyedInAnyRound(ctx context.Context, in WorkerSummaryEvalInput, round evidence.Ledger) (bool, error) {
	if in.SessionLedger == nil || guidance.LedgerHasSurveyHandle(round) {
		return guidance.LedgerHasSurveyHandle(round), nil
	}
	all, err := in.SessionLedger.LoadLedger(ctx, in.ChildSessionID)
	if err != nil {
		return false, fmt.Errorf("load worker evidence of earlier rounds: %w", err)
	}
	return guidance.LedgerHasSurveyHandle(all), nil
}

// decideWorkerSummary publishes facts and lets EvaluateBlock decide.
func decideWorkerSummary(
	ctx context.Context,
	in WorkerSummaryEvalInput,
	audit *citationGroundingAudit,
	summary string,
	obs workerSummaryObs,
	report WorkerCompletionReport,
) (WorkerSummaryEvalResult, error) {
	data := guidance.OffenderHintData(obs.Offenders)
	roots := in.citationRoots()
	if audit != nil {
		report.Findings = append([]WorkerFinding(nil), report.Findings...)
		for i, finding := range report.Findings {
			report.Findings[i].Cite = guidance.FindingCitation(roots, audit.ev, finding.Path, finding.Line, finding.Excerpt)
		}
		data = guidance.GroundingHintData(obs.Offenders, audit.ev)
	}
	observedValid := !obs.MissingReport && !obs.NoProse && !obs.NoSurveyEvidence && !obs.SurfaceClaimUngrounded && !obs.PageMeasureUngrounded && !obs.NoArtifact && len(obs.Offenders) == 0 && obs.MaxChars == 0
	if obs.MaxChars > 0 {
		data["actual_chars"], data["max_chars"] = obs.ActualChars, obs.MaxChars
	}
	for fact, citations := range obs.CitationFaults {
		data[fact] = citations
	}
	if in.Pipeline == nil || !in.Pipeline.AnchorEnforced(oar.AnchorWorkerReportCheck) {
		return WorkerSummaryEvalResult{Status: "complete", Summary: summary, Report: report, Grounding: audit.finish(observedValid, "", report)}, nil
	}
	gc := oar.NewGuardContext()
	gc.Session.SessionID = in.ChildSessionID
	gc.ObserveWorkerSessionRole()
	tools.RegisterRecoveryFacts(toolreach.WithRequest(ctx, in.Reach), gc)
	publishWorkerSummaryFacts(gc, in.AgentType, obs)
	putWorkerRejectData(gc, in.ChildSessionID, api.UserTurnOrdinal(in.ChildMessages), in.Reach, roots.VisibleRootIDs(), obs, data)
	var code policycode.Code
	var effect oarcore.Effect
	var copy map[string]string
	res, err := in.Pipeline.EvaluateBlock(ctx, oar.AnchorWorkerReportCheck, gc)
	if err != nil {
		return WorkerSummaryEvalResult{}, fmt.Errorf("evaluate worker.report_check: %w", err)
	}
	if res != nil && res.Decision != nil {
		d := res.Decision
		if d.Effect == oarcore.EffectBlock || d.Effect == oarcore.EffectNudge {
			code, copy, effect = d.Code, d.Copy, d.Effect
			if d.Data != nil {
				data = d.Data
			}
		}
	}
	status := "complete"
	if !code.IsZero() {
		status = "partial"
	}
	result := WorkerSummaryEvalResult{Status: status, Summary: summary, Report: report, HintCode: code, HintData: data, HintCopy: copy, HintEffect: effect}
	if audit != nil {
		result.Grounding = audit.finish(observedValid && code.IsZero(), code.String(), report)
	}
	return result, nil
}

// publishWorkerSummaryFacts sets worker.report_check observations.
func publishWorkerSummaryFacts(gc *oar.GuardContext, agentType string, obs workerSummaryObs) {
	if gc == nil {
		return
	}
	gc.Workers.AgentIsScout = prompts.AgentIsReadScout(agentType)
	gc.Workers.AgentIsImplementer = isImplementerAgent(agentType)
	gc.Grounding.WorkerSummaryPresent = !obs.NoProse && !obs.MissingReport && !obs.SpendLimitReached
	if obs.MissingReport {
		gc.Rejection.Missing = true
	}
	if obs.SpendLimitReached {
		gc.Rejection.ResourceLimit = true
	}
	if obs.MaxChars > 0 {
		gc.Rejection.RejectObservation = "summary_too_long"
	}
	gc.Grounding.ScoutSurveyEvidencePresent = !obs.NoSurveyEvidence
	gc.Grounding.WorkerArtifactPresent = !obs.NoArtifact
	gc.Grounding.SurfaceClaimUngrounded = obs.SurfaceClaimUngrounded
	gc.Grounding.PageMeasureUngrounded = obs.PageMeasureUngrounded
	if len(obs.UnobservedCitedHandles) > 0 {
		gc.Grounding.UnobservedCitedHandles = append([]string(nil), obs.UnobservedCitedHandles...)
	}
	if len(obs.UnobservedCitedURLs) > 0 {
		gc.Grounding.UnobservedCitedURLs = append([]string(nil), obs.UnobservedCitedURLs...)
	}
}

func putWorkerRejectData(gc *oar.GuardContext, sessionID string, currentTurn int, reach toolreach.Request, visibleRoots map[string]bool, obs workerSummaryObs, data map[string]any) {
	if gc == nil {
		return
	}
	seen := map[string]bool{}
	for _, code := range obs.RejectDataCodes {
		code = strings.TrimSpace(code)
		if code == "" || seen[code] {
			continue
		}
		seen[code] = true
		gc.PutRejectData(code, data)
	}
	if obs.NoProse {
		gc.PutRejectData(policycode.WorkerTurnNoProse.String(), data)
	}
	if obs.NoSurveyEvidence {
		gc.PutRejectData(policycode.WorkerScoutNoSurveyEvidence.String(), data)
	}
	if obs.SurfaceClaimUngrounded {
		gc.PutRejectData(policycode.SurfaceClaimUngrounded.String(), data)
	}
	if obs.PageMeasureUngrounded {
		gc.PutRejectData(policycode.PageMeasureUngrounded.String(), data)
	}
	if len(obs.UnobservedCitedHandles) > 0 {
		handleData := maps.Clone(data)
		if handleData == nil {
			handleData = map[string]any{}
		}
		lookupHandles := obs.UnobservedCitationHandles
		if len(lookupHandles) == 0 {
			lookupHandles = obs.UnobservedCitedHandles
		}
		if resolved, ok := evidence.ResolveUncreditedCitation(sessionID, currentTurn, lookupHandles, func(relation, rootID string) bool {
			return reach.RecordRelation(relation, rootID, visibleRoots)
		}); ok {
			maps.Copy(handleData, resolved.Facts())
		}
		gc.PutRejectData(policycode.WorkerEvidenceHandleUnknown.String(), handleData)
	}
	if len(obs.UnobservedCitedURLs) > 0 {
		gc.PutRejectData(policycode.WorkerUrlNotObserved.String(), data)
	}
	if obs.NoArtifact {
		gc.PutRejectData(policycode.WorkerSummaryNoArtifact.String(), data)
	}
}

func ungroundedCitationHandles(resolutions []evidence.Resolution) []string {
	var handles []string
	seen := map[string]bool{}
	for _, res := range resolutions {
		if res.Verdict.Grounded() {
			continue
		}
		h := strings.TrimSpace(res.Handle)
		if h == "" || seen[h] {
			continue
		}
		seen[h] = true
		handles = append(handles, h)
	}
	return handles
}

func workerNarrativeInput(report WorkerCompletionReport) guidance.WorkerNarrativeInput {
	notes := make([]string, 0, len(report.Findings))
	for _, f := range report.Findings {
		notes = append(notes, f.Note)
	}
	return guidance.WorkerNarrativeInput{
		Brief:         report.Brief,
		ObjectivesMet: report.ObjectivesMet,
		RemainingRisk: report.RemainingRisk,
		FindingNotes:  notes,
	}
}

func workerFindingsInput(findings []WorkerFinding) []guidance.WorkerFindingInput {
	if len(findings) == 0 {
		return nil
	}
	out := make([]guidance.WorkerFindingInput, 0, len(findings))
	for _, f := range findings {
		out = append(out, guidance.WorkerFindingInput{
			Path:     f.Path,
			Evidence: f.Evidence,
			Line:     f.Line,
			Excerpt:  f.Excerpt,
		})
	}
	return out
}

// toolMessageFailed trusts structured outcomes and treats empty unstamped rows as failures.
func toolMessageFailed(msg api.Message) bool {
	if tr := msg.ToolResult; tr != nil && tr.Outcome != "" {
		return tr.Outcome != api.ToolResultOutcomeCompleted
	}
	return strings.TrimSpace(msg.Content) == ""
}

// FormatFeedback preserves the occurrence's frozen copy through retry and delivery.
func (r WorkerSummaryEvalResult) FormatFeedback(ctx context.Context, hints *guidance.HintConfig) (string, error) {
	if r.HintCopy != nil {
		return guidance.RenderPolicyCopy(ctx, r.HintCode.String(), string(r.HintEffect), r.HintCopy, nil)
	}
	return guidance.FormatWorkerSummaryFeedback(hints, r.HintCode.String(), r.HintData)
}

// PolicyFeedback freezes the decision and its occurrence data for durable delivery.
func (r WorkerSummaryEvalResult) PolicyFeedback() *api.WorkerPolicyFeedback {
	if r.HintCode.IsZero() {
		return nil
	}
	return &api.WorkerPolicyFeedback{Code: r.HintCode.String(), Effect: string(r.HintEffect), Copy: maps.Clone(r.HintCopy), Details: jsonvalue.CloneMap(r.HintData)}
}

// dropUnobservedLines leaves a finding at its observed source when the line it names
// was not observed, and returns how each was cited. An assessment's citation backs a
// decision about a claim, so it keeps its line and goes back to the worker.
func dropUnobservedLines(report *WorkerCompletionReport, roots evidence.CitationRoots, ev evidence.Ledger) []string {
	inputs := workerFindingsInput(report.Findings)
	report.Findings = append([]WorkerFinding(nil), report.Findings...)
	var dropped []string
	for i, input := range inputs {
		if cited, ok := guidance.CitedLineUnobserved(roots, input, ev); ok {
			report.Findings[i].Line = 0
			dropped = append(dropped, cited)
		}
	}
	return dropped
}

// applyLineCorrections writes host-corrected lines and decoded excerpts back
// onto the citations they resolved; resolutions are index-aligned with
// workerReportCitations.
func applyLineCorrections(report *WorkerCompletionReport, resolutions []evidence.Resolution) int {
	next, corrected := 0, 0
	correct := func(line *int, excerpt *string) {
		if next < len(resolutions) {
			res := resolutions[next]
			if res.LineCorrectedFrom != 0 {
				*line = res.Line
				corrected++
			}
			if res.Verdict.Grounded() && *excerpt != "" && res.Excerpt != "" && res.Excerpt != strings.TrimSpace(*excerpt) {
				*excerpt = res.Excerpt
			}
		}
		next++
	}
	for i := range report.Findings {
		correct(&report.Findings[i].Line, &report.Findings[i].Excerpt)
	}
	if report.CoverageReview != nil {
		for a := range report.CoverageReview.Assessments {
			for c := range report.CoverageReview.Assessments[a].CitedEvidence {
				correct(&report.CoverageReview.Assessments[a].CitedEvidence[c].Line, &report.CoverageReview.Assessments[a].CitedEvidence[c].Excerpt)
			}
		}
	}
	return corrected
}

func workerReportCitations(report WorkerCompletionReport) []guidance.WorkerFindingInput {
	out := workerFindingsInput(report.Findings)
	if report.CoverageReview != nil {
		for _, assessment := range report.CoverageReview.Assessments {
			for _, citation := range assessment.CitedEvidence {
				out = append(out, guidance.WorkerFindingInput{Path: citation.Path, Evidence: citation.Handle, Line: citation.Line, Excerpt: citation.Excerpt})
			}
		}
	}
	return out
}
