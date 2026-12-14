package workeroutcomes

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// ReportEligibilityBlockReason classifies why a proposed final report cannot
// establish ordinary assignment completion.
type ReportEligibilityBlockReason string

const (
	EligibilityBlockNone                    ReportEligibilityBlockReason = ""
	EligibilityBlockUnknownWorkerRead       ReportEligibilityBlockReason = "unknown_worker_read"
	EligibilityBlockUnknownProgressRead     ReportEligibilityBlockReason = "unknown_progress_read"
	EligibilityBlockPendingOverlays         ReportEligibilityBlockReason = "pending_overlays"
	EligibilityBlockAskingDecisions         ReportEligibilityBlockReason = "asking_decisions"
	EligibilityBlockActionablePrerequisites ReportEligibilityBlockReason = "actionable_prerequisites"
	EligibilityBlockUnaccountedResults      ReportEligibilityBlockReason = "unaccounted_results"
	EligibilityBlockPendingDeliveries       ReportEligibilityBlockReason = "pending_deliveries"
	EligibilityBlockActiveWorkers           ReportEligibilityBlockReason = "active_workers"
	EligibilityBlockOpenProgress            ReportEligibilityBlockReason = "open_progress"
	EligibilityBlockSurfaceRequiresAction   ReportEligibilityBlockReason = "surface_requires_action"
)

const (
	remedyOverlayDisposition = "OVERLAY_DISPOSITION_REQUIRED_BEFORE_CLOSEOUT"
	remedyOpenProgress       = "PROGRESS_OPEN_BEFORE_CLOSEOUT"
	remedyHostTurnWait       = "COORDINATOR_HOST_TURN_REQUIRES_WAIT"
)

// ReportEligibilityRequest supplies all typed host facts needed to compute the
// shared assignment report eligibility decision for one observed version.
type ReportEligibilityRequest struct {
	// Inputs is the versioned DC01 parent worker reading projection.
	Inputs EligibilityInputs
	// HasInputs reports whether Inputs was populated from ReadParent. When false,
	// LegacyState and History supply the fallback worker counts for unit tests.
	HasInputs bool
	// Progress is the current scoped plan snapshot.
	Progress progress.Snapshot
	// ProgressReadFailed distinguishes an unavailable/failed progress read from
	// a known plan-free session. An unknown progress read can never certify
	// ordinary or forced settlement.
	ProgressReadFailed bool
	// SurfaceID and SurfaceMayFinish come from the surface catalog.
	SurfaceID        string
	SurfaceMayFinish bool
	// HostCycleTurn indicates a host-originated wake or worker-finished cycle.
	HostCycleTurn bool
	// BatchClosed indicates the coordinator batch is already closed.
	BatchClosed bool
	// DirectUserSideReply indicates a direct user turn that has not adopted or
	// modified the running background assignment (typed turn ownership only).
	DirectUserSideReply bool
	// WorkerChild, AskMode, PendingUserInput, PendingApproval, ForcedCloseout
	// are typed non-assignment-closeout / ownership flags.
	WorkerChild      bool
	AskMode          bool
	PendingUserInput bool
	PendingApproval  bool
	ForcedCloseout   bool
	// LegacyState and History are consulted only when HasInputs is false.
	LegacyState *surface.ImplementSessionState
	History     []api.Message
}

// ReportEligibilityDecision is the single shared assignment report eligibility
// decision consumed by report admission, citation repair gating, draft
// promotion, final publication, and turn settlement.
type ReportEligibilityDecision struct {
	Status                promptresult.EligibilityStatus
	Eligible              bool
	BlockReason           ReportEligibilityBlockReason
	RemedyCode            string
	WorkerGeneration      int64
	ProgressVersion       int64
	RunID                 string
	IntentID              string
	PendingProgressCount  int
	PendingRowIDs         []string
	HasActiveWorkers      bool
	HasPendingDeliveries  bool
	HasUnaccountedResults bool
	HasUnresolvedOverlays bool
	HasAskingDecisions    bool
	HasActionablePrereqs  bool
	HasOpenPartialOutcome bool
	PlanTerminalWithNA    bool
	SubstantiveKey        string
	Inputs                EligibilityInputs
}

// EvaluateReportEligibility computes the single shared assignment report
// eligibility decision from DC01's EligibilityInputs, current scoped progress,
// surface declaration, and typed turn ownership.
func EvaluateReportEligibility(req ReportEligibilityRequest) ReportEligibilityDecision {
	pendingIDs, planTerminalWithNA := progressEligibilityFacts(req.Progress)
	docVersion, docVersionOK := progressVersionInt64(req.Progress.DocumentVersion())
	progressReadFailed := req.ProgressReadFailed || !docVersionOK || req.Inputs.ProgressVersion < 0
	d := ReportEligibilityDecision{
		WorkerGeneration:     req.Inputs.WorkerGeneration,
		ProgressVersion:      req.Inputs.ProgressVersion,
		RunID:                strings.TrimSpace(req.Inputs.RunID),
		IntentID:             strings.TrimSpace(req.Inputs.IntentID),
		PendingProgressCount: len(pendingIDs),
		PendingRowIDs:        pendingIDs,
		PlanTerminalWithNA:   planTerminalWithNA,
		Inputs:               req.Inputs,
	}
	if d.ProgressVersion == 0 && docVersionOK {
		d.ProgressVersion = docVersion
	}
	if progressReadFailed {
		d.ProgressVersion = 0
	}
	if d.RunID == "" {
		d.RunID = strings.TrimSpace(req.Progress.RunID)
	}

	known := true
	if req.HasInputs {
		known = req.Inputs.Known
		d.HasActiveWorkers = req.Inputs.Obligations.HasActiveWork || req.Inputs.Work.RunnableCount > 0
		d.HasPendingDeliveries = req.Inputs.Obligations.HasPendingDeliveries
		d.HasUnaccountedResults = req.Inputs.Obligations.HasUnaccountedResults ||
			len(req.Inputs.Obligations.UnaccountedJobIDs) > 0 ||
			hasUnaccountedOutcomeJobs(req.Inputs.LatestEffectiveOutcomes)
		d.HasUnresolvedOverlays = req.Inputs.Obligations.HasUnresolvedOverlays
		d.HasAskingDecisions = req.Inputs.Obligations.HasAskingDecisions
		d.HasActionablePrereqs = req.Inputs.Obligations.HasActionablePrerequisites
		d.HasOpenPartialOutcome = hasLatestPartialOutcome(req.Inputs.LatestEffectiveOutcomes)
	} else if req.LegacyState != nil {
		known = !req.LegacyState.WorkerReadUnknown
		d.HasActiveWorkers = req.LegacyState.WorkersInFlight > 0
		d.HasUnresolvedOverlays = len(req.LegacyState.PendingOverlayIDs) > 0
		d.HasUnaccountedResults = req.LegacyState.WorkersDelivered > 0 || len(req.LegacyState.DeliveredJobIDs) > 0
		if d.PendingProgressCount == 0 && req.LegacyState.ProgressOpenCount > 0 {
			d.PendingProgressCount = req.LegacyState.ProgressOpenCount
		}
		if len(req.History) > 0 {
			d.HasOpenPartialOutcome = OpenRepairSinceUserIntent(req.History, false)
		}
	}

	// 1. Typed non-assignment-closeout / exempt ownership paths.
	if req.WorkerChild || req.AskMode || req.BatchClosed || req.PendingUserInput || req.PendingApproval {
		d.Status = promptresult.EligibilityStatusExempt
		d.Eligible = true
		d.SubstantiveKey = buildSubstantiveKey(req, d, known)
		return d
	}

	// 2. Separate informational side reply to a direct user turn while a
	// prior assignment has outstanding work (active workers, open progress, or
	// delivered/unaccounted results) and this turn has not adopted or modified it.
	if req.DirectUserSideReply && !req.HostCycleTurn && known && !progressReadFailed &&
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
		d.RemedyCode = remedyHostTurnWait
		d.SubstantiveKey = buildSubstantiveKey(req, d, known)
		return d
	}
	if progressReadFailed {
		d.Status = promptresult.EligibilityStatusUnknown
		d.Eligible = false
		d.BlockReason = EligibilityBlockUnknownProgressRead
		d.RemedyCode = remedyHostTurnWait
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
		d.RemedyCode = remedyOverlayDisposition
	case d.HasAskingDecisions:
		d.Status = promptresult.EligibilityStatusBlocked
		d.BlockReason = EligibilityBlockAskingDecisions
		d.RemedyCode = remedyHostTurnWait
	case d.HasActionablePrereqs:
		d.Status = promptresult.EligibilityStatusBlocked
		d.BlockReason = EligibilityBlockActionablePrerequisites
		d.RemedyCode = remedyHostTurnWait
	case d.HasUnaccountedResults:
		d.Status = promptresult.EligibilityStatusBlocked
		d.BlockReason = EligibilityBlockUnaccountedResults
		d.RemedyCode = remedyHostTurnWait
	case d.HasPendingDeliveries:
		d.Status = promptresult.EligibilityStatusBlocked
		d.BlockReason = EligibilityBlockPendingDeliveries
		d.RemedyCode = remedyHostTurnWait
	case d.HasActiveWorkers:
		d.Status = promptresult.EligibilityStatusBlocked
		d.BlockReason = EligibilityBlockActiveWorkers
		d.RemedyCode = remedyHostTurnWait
	case d.PendingProgressCount > 0:
		d.Status = promptresult.EligibilityStatusBlocked
		d.BlockReason = EligibilityBlockOpenProgress
		d.RemedyCode = remedyOpenProgress
	case req.HostCycleTurn && !req.SurfaceMayFinish:
		d.Status = promptresult.EligibilityStatusBlocked
		d.BlockReason = EligibilityBlockSurfaceRequiresAction
		d.RemedyCode = remedyHostTurnWait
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

// HasLiveDependency reports whether a live worker round or pending delivery
// owns continuation of the assignment.
func (d ReportEligibilityDecision) HasLiveDependency() bool {
	return d.HasActiveWorkers || d.HasPendingDeliveries
}

// Disposition projects the compact versioned disposition carried through
// promptloop to turn settlement (DC03).
func (d ReportEligibilityDecision) Disposition() *promptresult.EligibilityDisposition {
	return &promptresult.EligibilityDisposition{
		Status:                d.Status,
		BlockReason:           string(d.BlockReason),
		RemedyCode:            d.RemedyCode,
		WorkerGeneration:      d.WorkerGeneration,
		ProgressVersion:       d.ProgressVersion,
		RunID:                 d.RunID,
		IntentID:              d.IntentID,
		PendingProgressCount:  d.PendingProgressCount,
		PendingRows:           slices.Clone(d.PendingRowIDs),
		HasActiveWorkers:      d.HasActiveWorkers,
		HasPendingDeliveries:  d.HasPendingDeliveries,
		HasUnaccountedResults: d.HasUnaccountedResults,
		HasUnresolvedOverlays: d.HasUnresolvedOverlays,
		HasAskingDecisions:    d.HasAskingDecisions,
		HasActionablePrereqs:  d.HasActionablePrereqs,
		HasOpenPartialOutcome: d.HasOpenPartialOutcome,
		PlanTerminalWithNA:    d.PlanTerminalWithNA,
		SubstantiveKey:        d.SubstantiveKey,
	}
}

// StaleAgainst reports whether observed versions or substantive state changed
// between d and current.
func (d ReportEligibilityDecision) StaleAgainst(current ReportEligibilityDecision) bool {
	return d.WorkerGeneration != current.WorkerGeneration ||
		d.ProgressVersion != current.ProgressVersion ||
		d.RunID != current.RunID ||
		d.IntentID != current.IntentID ||
		d.Status != current.Status ||
		d.SubstantiveKey != current.SubstantiveKey
}

func progressVersionInt64(v uint64) (int64, bool) {
	if v > math.MaxInt64 {
		return 0, false
	}
	return int64(v), true
}

func progressEligibilityFacts(snap progress.Snapshot) (pendingIDs []string, terminalWithNA bool) {
	hasNA := false
	for _, row := range snap.Rows {
		switch row.State {
		case progress.ProgressStatePending:
			id := strings.TrimSpace(row.ID)
			if id == "" {
				id = "pending"
			}
			pendingIDs = append(pendingIDs, id)
		case progress.ProgressStateNA:
			hasNA = true
		}
	}
	sort.Strings(pendingIDs)
	return pendingIDs, snap.AllTerminal() && hasNA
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
		if o.State == workerstate.Failed {
			return true
		}
		switch strings.ToLower(strings.TrimSpace(o.OutcomeStatus)) {
		case "partial", "blocked", "failed":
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
	fmt.Fprintf(&b, "owner=%s|run=%s|intent=%s|reason=%s|known=%t",
		strings.TrimSpace(req.Inputs.CoordinatorSessionID),
		d.RunID,
		d.IntentID,
		d.BlockReason,
		known,
	)
	if len(d.PendingRowIDs) > 0 {
		fmt.Fprintf(&b, "|pending=%s", strings.Join(d.PendingRowIDs, ","))
	} else if d.PendingProgressCount > 0 {
		fmt.Fprintf(&b, "|pending_count=%d", d.PendingProgressCount)
	}
	if req.HasInputs {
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
	} else if req.LegacyState != nil {
		if len(req.LegacyState.PendingOverlayIDs) > 0 {
			ids := slices.Clone(req.LegacyState.PendingOverlayIDs)
			sort.Strings(ids)
			fmt.Fprintf(&b, "|overlays=%s", strings.Join(ids, ","))
		}
		if req.LegacyState.WorkersInFlight > 0 {
			fmt.Fprintf(&b, "|inflight=%d", req.LegacyState.WorkersInFlight)
		}
	}
	return b.String()
}
