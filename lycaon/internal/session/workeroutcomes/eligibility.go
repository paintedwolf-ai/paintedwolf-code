package workeroutcomes

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/pkg/api"
)

// ReportEligibilityBlockReason classifies why a proposed final report cannot
// establish ordinary assignment completion.
type ReportEligibilityBlockReason string

const (
	EligibilityBlockUnknownWorkerRead       ReportEligibilityBlockReason = "unknown_worker_read"
	EligibilityBlockUnknownProgressRead     ReportEligibilityBlockReason = "unknown_progress_read"
	EligibilityBlockPendingOverlays         ReportEligibilityBlockReason = "pending_overlays"
	EligibilityBlockAskingDecisions         ReportEligibilityBlockReason = "asking_decisions"
	EligibilityBlockActionablePrerequisites ReportEligibilityBlockReason = "actionable_prerequisites"
	EligibilityBlockUnaccountedResults      ReportEligibilityBlockReason = "unaccounted_results"
	EligibilityBlockPendingDeliveries       ReportEligibilityBlockReason = "pending_deliveries"
	EligibilityBlockActiveWorkers           ReportEligibilityBlockReason = "active_workers"
	EligibilityBlockOpenProgress            ReportEligibilityBlockReason = "open_progress"
	EligibilityBlockUnknownCheckRead        ReportEligibilityBlockReason = "unknown_check_read"
	EligibilityBlockSourceVerification      ReportEligibilityBlockReason = "source_verification"
	EligibilityBlockSurfaceRequiresAction   ReportEligibilityBlockReason = "surface_requires_action"
)

// ReportEligibilityRequest supplies all typed host facts needed to compute the
// shared assignment report eligibility decision for one observed version.
type ReportEligibilityRequest struct {
	// Inputs is the versioned parent worker reading projection. A zero value
	// (Known == false) fails closed as unknown_worker_read.
	Inputs EligibilityInputs
	// Progress is the current scoped plan snapshot.
	Progress progress.Snapshot
	// ProgressUnread is why Progress is not known; it then certifies no
	// ordinary or forced settlement.
	ProgressUnread error
	// SurfaceMayFinish reports whether the active surface may finish with user prose.
	SurfaceMayFinish bool
	// HostCycleTurn indicates a host-originated wake or worker-finished cycle.
	HostCycleTurn bool
	// DirectUserSideReply indicates a direct user turn that has not adopted or
	// modified the running background assignment (typed turn ownership only).
	DirectUserSideReply bool
	// WorkerChild, AskMode, and PendingUserInput are typed non-assignment-closeout
	// ownership flags.
	WorkerChild      bool
	AskMode          bool
	PendingUserInput bool
	// Report phases own the reply even without a new tool effect.
	ReportPhaseActive bool
	// ReportPhaseUnread is why ReportPhaseActive is not known; no reply then
	// passes as a side reply.
	ReportPhaseUnread error
	// Only current, host-verified failures permit a blocked report.
	BlockedVerificationRowIDs map[string]struct{}
	// SourceVerifyBlocked records a host-observed source verification blocker
	// (current failed/unverifiable check or unavailable execution tools) so it
	// yields blocked_report instead of falling through to ordinary completion.
	SourceVerifyBlocked bool
	// SourceVerifyBlockerKey identifies the exact host source-verification
	// blocker evidence for revalidation across promotion and delivery.
	SourceVerifyBlockerKey string
	// SourceVerifyReadFailed keeps an unreadable source verification state unknown.
	SourceVerifyReadFailed bool
}

// ReportEligibilityDecision is the single shared assignment report eligibility
// decision consumed by report admission, citation repair gating, draft
// promotion, final publication, and turn settlement.
type ReportEligibilityDecision struct {
	Status      promptresult.EligibilityStatus
	Eligible    bool
	BlockReason ReportEligibilityBlockReason
	// Unread is what kept an unknown decision from being made.
	Unread               error
	RemedyCode           string
	WorkerGeneration     int64
	ProgressVersion      int64
	RunID                string
	IntentID             string
	PendingProgressCount int
	PendingRowIDs        []string
	// PendingLabels are the pending items in plan order.
	PendingLabels []string
	// FailedChecks counts the pending items whose current check failed.
	FailedChecks           int
	HasActiveWorkers       bool
	HasPendingDeliveries   bool
	HasUnaccountedResults  bool
	HasUnresolvedOverlays  bool
	HasAskingDecisions     bool
	HasActionablePrereqs   bool
	HasOpenPartialOutcome  bool
	PlanTerminalWithNA     bool
	SourceVerifyBlocked    bool
	SourceVerifyBlockerKey string
	SubstantiveKey         string
	Inputs                 EligibilityInputs
}

// EvaluateReportEligibility computes the single shared assignment report
// eligibility decision from EligibilityInputs, current scoped progress,
// surface declaration, and typed turn ownership.
func EvaluateReportEligibility(req ReportEligibilityRequest) ReportEligibilityDecision {
	pendingIDs, allPendingBlockedVerif, planTerminalWithNA := progressEligibilityFacts(req.Progress, req.BlockedVerificationRowIDs)
	docVersion, versionErr := req.Progress.StoredVersion()
	progressUnread := errors.Join(req.ProgressUnread, versionErr)
	if req.Inputs.ProgressVersion < 0 {
		progressUnread = errors.Join(progressUnread, fmt.Errorf("progress version %d: %w", req.Inputs.ProgressVersion, db.ErrDamaged))
	}
	d := ReportEligibilityDecision{
		WorkerGeneration:       req.Inputs.WorkerGeneration,
		ProgressVersion:        req.Inputs.ProgressVersion,
		RunID:                  strings.TrimSpace(req.Inputs.RunID),
		IntentID:               strings.TrimSpace(req.Inputs.IntentID),
		PendingProgressCount:   len(pendingIDs),
		PendingRowIDs:          pendingIDs,
		PendingLabels:          pendingLabels(req.Progress),
		FailedChecks:           failedChecks(pendingIDs, req.BlockedVerificationRowIDs),
		PlanTerminalWithNA:     planTerminalWithNA,
		SourceVerifyBlocked:    req.SourceVerifyBlocked,
		SourceVerifyBlockerKey: req.SourceVerifyBlockerKey,
		Inputs:                 req.Inputs,
	}
	if d.ProgressVersion == 0 {
		d.ProgressVersion = docVersion
	}
	if progressUnread != nil {
		d.ProgressVersion = 0
	}
	if d.RunID == "" {
		d.RunID = strings.TrimSpace(req.Progress.RunID)
	}

	known := req.Inputs.Known
	d.HasActiveWorkers = req.Inputs.Obligations.HasActiveWork || req.Inputs.Work.RunnableCount > 0
	d.HasPendingDeliveries = req.Inputs.Obligations.HasPendingDeliveries
	d.HasUnaccountedResults = req.Inputs.Obligations.HasUnaccountedResults ||
		len(req.Inputs.Obligations.UnaccountedJobIDs) > 0 ||
		hasUnaccountedOutcomeJobs(req.Inputs.LatestEffectiveOutcomes)
	d.HasUnresolvedOverlays = req.Inputs.Obligations.HasUnresolvedOverlays
	d.HasAskingDecisions = req.Inputs.Obligations.HasAskingDecisions
	d.HasActionablePrereqs = req.Inputs.Obligations.HasActionablePrerequisites
	d.HasOpenPartialOutcome = hasLatestPartialOutcome(req.Inputs.LatestEffectiveOutcomes)

	// 1. Typed non-assignment-closeout / exempt ownership paths.
	if req.WorkerChild || req.AskMode || req.PendingUserInput {
		d.Status = promptresult.EligibilityStatusExempt
		d.Eligible = true
		d.SubstantiveKey = buildSubstantiveKey(req, d, known)
		return d
	}

	// 2. Separate informational side reply to a direct user turn while a
	// prior assignment has outstanding work (active workers, open progress, or
	// delivered/unaccounted results) and this turn has not adopted or modified it.
	if req.DirectUserSideReply && !req.ReportPhaseActive && req.ReportPhaseUnread == nil && !req.HostCycleTurn && known && progressUnread == nil &&
		(d.HasActiveWorkers || d.PendingProgressCount > 0 || d.HasUnaccountedResults || d.HasPendingDeliveries) &&
		!d.HasUnresolvedOverlays && !d.HasAskingDecisions &&
		!d.HasActionablePrereqs && req.SurfaceMayFinish {
		d.Status = promptresult.EligibilityStatusSideReply
		d.Eligible = true
		d.SubstantiveKey = buildSubstantiveKey(req, d, known)
		return d
	}

	// 3. Unknown/unavailable worker or progress reading can never erase pending
	// work or certify ordinary or forced settlement.
	if !known {
		d.Status = promptresult.EligibilityStatusUnknown
		d.Eligible = false
		d.BlockReason = EligibilityBlockUnknownWorkerRead
		if req.Inputs.Unknown != nil {
			d.Unread = req.Inputs.Unknown
		}
		d.RemedyCode = policycode.CoordinatorHostTurnRequiresWait.String()
		d.SubstantiveKey = buildSubstantiveKey(req, d, known)
		return d
	}
	if progressUnread != nil {
		d.Status = promptresult.EligibilityStatusUnknown
		d.Eligible = false
		d.BlockReason = EligibilityBlockUnknownProgressRead
		d.Unread = progressUnread
		d.RemedyCode = policycode.CoordinatorHostTurnRequiresWait.String()
		d.SubstantiveKey = buildSubstantiveKey(req, d, false)
		return d
	}
	if req.SourceVerifyReadFailed {
		d.Status = promptresult.EligibilityStatusUnknown
		d.Eligible = false
		d.BlockReason = EligibilityBlockUnknownCheckRead
		d.RemedyCode = policycode.CoordinatorHostTurnRequiresWait.String()
		d.SubstantiveKey = buildSubstantiveKey(req, d, false)
		return d
	}

	// 4. Priority-ordered blocking obligations: existing overlay, decision,
	// prerequisite, reconciliation, and active-work remedies take precedence
	// before open progress or surface checks. One actionable remedy per decision.
	switch {
	case d.HasUnresolvedOverlays:
		d.Status = promptresult.EligibilityStatusBlocked
		d.BlockReason = EligibilityBlockPendingOverlays
		d.RemedyCode = policycode.OverlayDispositionRequiredBeforeCloseout.String()
	case d.HasAskingDecisions:
		d.Status = promptresult.EligibilityStatusBlocked
		d.BlockReason = EligibilityBlockAskingDecisions
		d.RemedyCode = policycode.CoordinatorHostTurnRequiresWait.String()
	case d.HasActionablePrereqs:
		d.Status = promptresult.EligibilityStatusBlocked
		d.BlockReason = EligibilityBlockActionablePrerequisites
		d.RemedyCode = policycode.CoordinatorHostTurnRequiresWait.String()
	case d.HasUnaccountedResults:
		d.Status = promptresult.EligibilityStatusBlocked
		d.BlockReason = EligibilityBlockUnaccountedResults
		d.RemedyCode = policycode.CoordinatorHostTurnRequiresWait.String()
	case d.HasPendingDeliveries:
		d.Status = promptresult.EligibilityStatusBlocked
		d.BlockReason = EligibilityBlockPendingDeliveries
		d.RemedyCode = policycode.CoordinatorHostTurnRequiresWait.String()
	case d.HasActiveWorkers:
		d.Status = promptresult.EligibilityStatusBlocked
		d.BlockReason = EligibilityBlockActiveWorkers
		d.RemedyCode = policycode.CoordinatorHostTurnRequiresWait.String()
	case d.PendingProgressCount > 0:
		if allPendingBlockedVerif && !(req.HostCycleTurn && !req.SurfaceMayFinish) {
			d.Status = promptresult.EligibilityStatusBlockedReport
		} else {
			d.Status = promptresult.EligibilityStatusBlocked
		}
		d.BlockReason = EligibilityBlockOpenProgress
		d.RemedyCode = policycode.ProgressOpenBeforeCloseout.String()
	case req.SourceVerifyBlocked && !(req.HostCycleTurn && !req.SurfaceMayFinish):
		d.Status = promptresult.EligibilityStatusBlockedReport
		d.BlockReason = EligibilityBlockSourceVerification
		d.RemedyCode = policycode.SourceEvidenceUnmetBeforeCloseout.String()
	case req.HostCycleTurn && !req.SurfaceMayFinish:
		d.Status = promptresult.EligibilityStatusBlocked
		d.BlockReason = EligibilityBlockSurfaceRequiresAction
		d.RemedyCode = policycode.CoordinatorHostTurnRequiresWait.String()
	default:
		d.Status = promptresult.EligibilityStatusEligible
		d.Eligible = true
	}

	d.SubstantiveKey = buildSubstantiveKey(req, d, known)
	return d
}

// WorkersIdleForCloseout reports whether worker execution and worker-owned
// obligations are clear for closeout guards. Unknown reads are never idle.
func (d ReportEligibilityDecision) WorkersIdleForCloseout() bool {
	if d.Status == promptresult.EligibilityStatusUnknown {
		return false
	}
	return !d.HasActiveWorkers &&
		!d.HasPendingDeliveries &&
		!d.HasAskingDecisions &&
		!d.HasActionablePrereqs &&
		!d.HasUnaccountedResults
}

// Disposition projects the compact versioned disposition carried through
// promptloop to turn settlement.
func (d ReportEligibilityDecision) Disposition() *promptresult.EligibilityDisposition {
	return &promptresult.EligibilityDisposition{
		Status:                 d.Status,
		BlockReason:            string(d.BlockReason),
		Unread:                 d.Unread,
		RemedyCode:             d.RemedyCode,
		RefusalFacts:           d.RefusalFacts(),
		WorkerGeneration:       d.WorkerGeneration,
		ProgressVersion:        d.ProgressVersion,
		RunID:                  d.RunID,
		IntentID:               d.IntentID,
		PendingProgressCount:   d.PendingProgressCount,
		PendingRows:            slices.Clone(d.PendingRowIDs),
		HasActiveWorkers:       d.HasActiveWorkers,
		HasPendingDeliveries:   d.HasPendingDeliveries,
		HasUnaccountedResults:  d.HasUnaccountedResults,
		HasUnresolvedOverlays:  d.HasUnresolvedOverlays,
		HasAskingDecisions:     d.HasAskingDecisions,
		HasActionablePrereqs:   d.HasActionablePrereqs,
		HasOpenPartialOutcome:  d.HasOpenPartialOutcome,
		PlanTerminalWithNA:     d.PlanTerminalWithNA,
		SourceVerifyBlocked:    d.SourceVerifyBlocked,
		SourceVerifyBlockerKey: d.SourceVerifyBlockerKey,
		SubstantiveKey:         d.SubstantiveKey,
	}
}

func progressEligibilityFacts(snap progress.Snapshot, blockedRowIDs map[string]struct{}) (pendingIDs []string, allPendingBlockedVerif bool, terminalWithNA bool) {
	hasNA := false
	unblockedPending := 0
	for _, row := range snap.Rows {
		switch row.State {
		case progress.ProgressStatePending:
			id := strings.TrimSpace(row.ID)
			if id == "" {
				id = "pending"
				unblockedPending++
			} else if _, ok := blockedRowIDs[id]; !ok {
				unblockedPending++
			}
			pendingIDs = append(pendingIDs, id)
		case progress.ProgressStateNA:
			hasNA = true
		}
	}
	sort.Strings(pendingIDs)
	return pendingIDs, len(pendingIDs) > 0 && unblockedPending == 0, snap.AllTerminal() && hasNA
}

func hasUnaccountedOutcomeJobs(outcomes []WorkerOutcomeFact) bool {
	for _, o := range outcomes {
		if len(o.UnaccountedJobs) > 0 {
			return true
		}
	}
	return false
}

func hasLatestPartialOutcome(outcomes []WorkerOutcomeFact) bool {
	for _, o := range outcomes {
		if o.State == api.WorkerStateFailed || outcomeLeftWorkOpen(o.OutcomeStatus) {
			return true
		}
	}
	return false
}

// buildSubstantiveKey keys the unchanged-blocked-state recovery allowance to
// owner, run, intent, block reason, known flag, pending row IDs (excluding
// labels), and substantive outstanding worker/obligation identities.
func buildSubstantiveKey(req ReportEligibilityRequest, d ReportEligibilityDecision, known bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "owner=%s|run=%s|intent=%s|status=%s|reason=%s|known=%t",
		strings.TrimSpace(req.Inputs.CoordinatorSessionID),
		d.RunID,
		d.IntentID,
		d.Status,
		d.BlockReason,
		known,
	)
	if len(d.PendingRowIDs) > 0 {
		fmt.Fprintf(&b, "|pending=%s", strings.Join(d.PendingRowIDs, ","))
	} else if d.PendingProgressCount > 0 {
		fmt.Fprintf(&b, "|pending_count=%d", d.PendingProgressCount)
	}
	if len(req.Inputs.Obligations.PendingOverlayJobIDs) > 0 {
		fmt.Fprintf(&b, "|overlays=%s", strings.Join(req.Inputs.Obligations.PendingOverlayJobIDs, ","))
	}
	if len(req.Inputs.Obligations.AskingJobIDs) > 0 {
		fmt.Fprintf(&b, "|asking=%s", strings.Join(req.Inputs.Obligations.AskingJobIDs, ","))
	}
	if len(req.Inputs.Obligations.ActionableDependentJobIDs) > 0 {
		fmt.Fprintf(&b, "|prereqs=%s", strings.Join(req.Inputs.Obligations.ActionableDependentJobIDs, ","))
	}
	if len(req.Inputs.Obligations.UnaccountedJobIDs) > 0 {
		fmt.Fprintf(&b, "|unaccounted=%s", strings.Join(req.Inputs.Obligations.UnaccountedJobIDs, ","))
	}
	if len(req.Inputs.Obligations.PendingDeliveryJobs) > 0 {
		fmt.Fprintf(&b, "|deliveries=%s", strings.Join(req.Inputs.Obligations.PendingDeliveryJobs, ","))
	}
	if len(req.Inputs.WholeSet.OutstandingWorkers) > 0 {
		ids := make([]string, 0, len(req.Inputs.WholeSet.OutstandingWorkers))
		for _, w := range req.Inputs.WholeSet.OutstandingWorkers {
			ids = append(ids, fmt.Sprintf("%s#%d:%s", w.WorkerID, w.Ordinal, w.JobID))
		}
		sort.Strings(ids)
		fmt.Fprintf(&b, "|active=%s", strings.Join(ids, ","))
	}
	return b.String()
}
