package questionledgers

import (
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// TaskState is the closed shared vocabulary for tasks.state.
type TaskState string

const (
	TaskQueued  TaskState = "queued"
	TaskRunning TaskState = "running"
	TaskWaiting TaskState = "waiting"
	TaskDone    TaskState = "done"
)

// TaskOutcome is the closed shared vocabulary for tasks.outcome.
type TaskOutcome string

const (
	OutcomeLost       TaskOutcome = "lost"
	OutcomeFailed     TaskOutcome = "failed"
	OutcomeNotRun     TaskOutcome = "not_run"
	OutcomeCanceled   TaskOutcome = "canceled"
	OutcomePartial    TaskOutcome = "partial"
	OutcomeSuperseded TaskOutcome = "superseded"
	OutcomeSucceeded  TaskOutcome = "succeeded"
)

var taskOutcomes = []TaskOutcome{
	OutcomeLost,
	OutcomeFailed,
	OutcomeNotRun,
	OutcomeCanceled,
	OutcomePartial,
	OutcomeSuperseded,
	OutcomeSucceeded,
}

// TaskOutcomes lists every outcome a finished task can have.
func TaskOutcomes() []TaskOutcome { return slices.Clone(taskOutcomes) }

// ValidTaskOutcome reports whether o is in the closed tasks.outcome vocabulary.
func ValidTaskOutcome(o string) bool {
	return slices.Contains(taskOutcomes, TaskOutcome(o))
}

// RequirementState is the closed shared vocabulary for requirements.state.
type RequirementState string

const (
	ReqBlocked RequirementState = "blocked"
	ReqUnknown RequirementState = "unknown"
	ReqOpen    RequirementState = "open"
	ReqMet     RequirementState = "met"
	ReqVoid    RequirementState = "void"
)

var requirementStates = []RequirementState{ReqBlocked, ReqUnknown, ReqOpen, ReqMet, ReqVoid}

// RequirementStates lists every state a requirement can have.
func RequirementStates() []RequirementState { return slices.Clone(requirementStates) }

// ValidRequirementState reports whether s is in the closed requirements.state
// vocabulary.
func ValidRequirementState(s string) bool {
	return slices.Contains(requirementStates, RequirementState(s))
}

// TaskMapping is the catalog mapping of a host status into tasks columns.
type TaskMapping struct {
	State    TaskState
	SubState string
	Outcome  TaskOutcome
}

// MapWorkerStatus is the one mapping from a worker job to its task row, used by
// the relation and by the worker_finished event. The job's status decides the
// state. resultStatus, empty when the job recorded no result, decides the
// sub_state and outcome of a finished job. An unknown status is refused.
func MapWorkerStatus(jobStatus api.WorkerStatus, resultStatus string) (TaskMapping, error) {
	resultStatus = strings.TrimSpace(resultStatus)
	switch jobStatus {
	case api.WorkerStatusPending:
		return TaskMapping{State: TaskQueued, SubState: string(jobStatus)}, nil
	case api.WorkerStatusRunning:
		return TaskMapping{State: TaskRunning, SubState: string(jobStatus)}, nil
	case api.WorkerStatusWaiting, api.WorkerStatusHeld:
		if resultStatus == string(api.WorkerSummaryStatusNeedsDecision) {
			return TaskMapping{State: TaskWaiting, SubState: "parked"}, nil
		}
		return TaskMapping{State: TaskWaiting, SubState: string(jobStatus)}, nil
	case api.WorkerStatusComplete, api.WorkerStatusFailed, api.WorkerStatusCanceled:
		if resultStatus == "" {
			resultStatus = string(jobStatus)
		}
		outcome, ok := finishedWorkerOutcome(api.WorkerSummaryStatus(resultStatus))
		if !ok {
			return TaskMapping{}, fmt.Errorf("questionledgers: unknown worker result status %q", resultStatus)
		}
		return TaskMapping{State: TaskDone, SubState: resultStatus, Outcome: outcome}, nil
	default:
		return TaskMapping{}, fmt.Errorf("questionledgers: unknown worker status %q", jobStatus)
	}
}

// finishedWorkerOutcome names what a finished job achieved. Open work succeeded
// and awaits its changes; held or undecided work ended without finishing.
func finishedWorkerOutcome(status api.WorkerSummaryStatus) (TaskOutcome, bool) {
	switch status {
	case api.WorkerSummaryStatusComplete, api.WorkerSummaryStatusOpen:
		return OutcomeSucceeded, true
	case api.WorkerSummaryStatusPartial, api.WorkerSummaryStatusHeld, api.WorkerSummaryStatusNeedsDecision:
		return OutcomePartial, true
	case api.WorkerSummaryStatusFailed:
		return OutcomeFailed, true
	case api.WorkerSummaryStatusCanceled:
		return OutcomeCanceled, true
	}
	return "", false
}

// MapScanStatus is the single catalog-backed mapping from api.CodeScanStatus to
// (state, sub_state, outcome). Empty or unknown statuses are refused.
func MapScanStatus(status api.CodeScanStatus) (TaskMapping, error) {
	switch status {
	case api.CodeScanStatusPending:
		return TaskMapping{State: TaskQueued, SubState: string(status)}, nil
	case api.CodeScanStatusRunning:
		return TaskMapping{State: TaskRunning, SubState: string(status)}, nil
	case api.CodeScanStatusComplete:
		return TaskMapping{State: TaskDone, SubState: string(status), Outcome: OutcomeSucceeded}, nil
	case api.CodeScanStatusFailed:
		return TaskMapping{State: TaskDone, SubState: string(status), Outcome: OutcomeFailed}, nil
	case api.CodeScanStatusTimedOut:
		return TaskMapping{State: TaskDone, SubState: string(status), Outcome: OutcomeFailed}, nil
	case api.CodeScanStatusCanceled:
		return TaskMapping{State: TaskDone, SubState: string(status), Outcome: OutcomeCanceled}, nil
	case api.CodeScanStatusSuperseded:
		return TaskMapping{State: TaskDone, SubState: string(status), Outcome: OutcomeSuperseded}, nil
	default:
		return TaskMapping{}, fmt.Errorf("questionledgers: unknown scan status %q", status)
	}
}

// MapVerification maps what one verification established to its task columns.
// Only a decided check passed or failed. One that was refused or skipped did not
// run, and one that decided nothing is partial.
func MapVerification(decision api.VerificationDecision, refused bool) (TaskMapping, error) {
	switch decision {
	case api.VerificationDecisionVerified:
		return TaskMapping{State: TaskDone, SubState: "completed", Outcome: OutcomeSucceeded}, nil
	case api.VerificationDecisionFailed:
		return TaskMapping{State: TaskDone, SubState: "completed", Outcome: OutcomeFailed}, nil
	case api.VerificationDecisionSkipped:
		return TaskMapping{State: TaskDone, SubState: "completed", Outcome: OutcomeNotRun}, nil
	case api.VerificationDecisionUnverified:
		if refused {
			return TaskMapping{State: TaskDone, SubState: "refused", Outcome: OutcomeNotRun}, nil
		}
		return TaskMapping{State: TaskDone, SubState: "incomplete", Outcome: OutcomePartial}, nil
	default:
		return TaskMapping{}, fmt.Errorf("questionledgers: unknown verification decision %q", decision)
	}
}

// childReasons are the states a parent takes from its children, worst first.
var childReasons = []struct {
	state  RequirementState
	reason string
}{{ReqBlocked, "child_blocked"}, {ReqUnknown, "child_unknown"}, {ReqOpen, "child_open"}, {ReqMet, ""}}

// AggregateRequirement gives a parent the worst state of its children and the
// reason for it. Void children do not count. A parent with no other child is
// open, for the reason empty.
func AggregateRequirement(children []RequirementState, empty string) (RequirementState, string) {
	for _, c := range childReasons {
		if slices.Contains(children, c.state) {
			return c.state, c.reason
		}
	}
	return ReqOpen, empty
}

// MapCheckDecision maps the decision in force on a check to the state of its
// requirement when the decision was made.
func MapCheckDecision(decision api.VerificationDecision) (RequirementState, error) {
	switch decision {
	case api.VerificationDecisionVerified:
		return ReqMet, nil
	case api.VerificationDecisionFailed:
		return ReqBlocked, nil
	case api.VerificationDecisionSkipped, api.VerificationDecisionUnverified:
		return ReqOpen, nil
	default:
		return "", fmt.Errorf("questionledgers: unknown verification decision %q", decision)
	}
}

// MapPromotionState maps worker_jobs.merge_status and the result disposition's
// change_state to the promotion requirement's (state, reason).
func MapPromotionState(mergeStatus, changeState string) (RequirementState, string, bool) {
	switch strings.TrimSpace(changeState) {
	case "shelved":
		return ReqVoid, "shelved", true
	case "rejected":
		return ReqVoid, "rejected", true
	}
	switch strings.TrimSpace(mergeStatus) {
	case "pending":
		return ReqOpen, "awaiting_promotion", true
	case "applying", "rebasing":
		return ReqMet, "promoting", true
	case "merged":
		return ReqMet, "promoted", true
	case "rejected":
		return ReqVoid, "rejected", true
	case "aborted", "orphaned":
		return ReqVoid, "withdrawn", true
	default:
		return "", "", false
	}
}

// EventAudience names how AppendEventTx derives the authoritative visible
// session set from database topology.
type EventAudience string

const (
	AudienceWorkerJob         EventAudience = "worker_job"         // parent_session_id + child_session_id of worker_jobs(task_id)
	AudienceWorkerCoordinator EventAudience = "worker_coordinator" // parent_session_id only of worker_jobs(task_id)
	AudienceScanSession       EventAudience = "scan_session"       // session_id(s) in session_scan_bindings(task_id)
	AudienceOwnedSession      EventAudience = "owned_session"      // explicit SessionID verified against sessions(id)
)

// EventKindSpec declares the closed shape, permission kind, and authoritative
// audience derivation rule for one events.kind value.
type EventKindSpec struct {
	Kind                string
	PermissionKind      string // "coordination" or "session"
	Audience            EventAudience
	HasTaskID           bool
	TaskIDOptional      bool
	HasRequirementID    bool
	HasTaskOutcome      bool
	HasRequirementState bool
	HasReason           bool
	// KeptWithSession events are the only record of what they say. Each
	// belongs to the session that wrote it, in whatever epoch the ledger is.
	KeptWithSession bool
	SinceOpenTarget string
}

// eventCatalog is the single authoritative catalog of closed event kinds,
// shared by AppendEventTx and ReadEvents. A kind joins it with its writer,
// because an agent may wait on any kind listed here.
var eventCatalog = map[string]EventKindSpec{
	"worker_finished": {
		Kind:           "worker_finished",
		PermissionKind: "coordination",
		Audience:       AudienceWorkerJob,
		HasTaskID:      true,
		HasTaskOutcome: true,
	},
	"leg_finished": {
		Kind:           "leg_finished",
		PermissionKind: "coordination",
		Audience:       AudienceWorkerJob,
		HasTaskID:      true,
	},
	"notice": {
		Kind:           "notice",
		PermissionKind: "coordination",
		Audience:       AudienceWorkerJob,
		HasTaskID:      true,
	},
	"message": {
		Kind:           "message",
		PermissionKind: "coordination",
		Audience:       AudienceWorkerJob,
		HasTaskID:      true,
	},
	"decision_opened": {
		Kind:                "decision_opened",
		PermissionKind:      "coordination",
		Audience:            AudienceWorkerJob,
		HasTaskID:           true,
		HasRequirementID:    true,
		HasRequirementState: true,
		SinceOpenTarget:     "decision",
	},
	"worker_blocked": {
		Kind:                "worker_blocked",
		PermissionKind:      "coordination",
		Audience:            AudienceWorkerJob,
		HasTaskID:           true,
		HasRequirementID:    true,
		HasRequirementState: true,
	},
	"result_published": {
		Kind:           "result_published",
		PermissionKind: "coordination",
		Audience:       AudienceWorkerJob,
		HasTaskID:      true,
	},
	"promotion_opened": {
		Kind:                "promotion_opened",
		PermissionKind:      "coordination",
		Audience:            AudienceWorkerCoordinator,
		HasTaskID:           true,
		HasRequirementID:    true,
		HasRequirementState: true,
	},
	"scan_finished": {
		Kind:           "scan_finished",
		PermissionKind: "session",
		Audience:       AudienceScanSession,
		HasTaskID:      true,
		HasTaskOutcome: true,
	},
	"objective_declared": {
		Kind:                "objective_declared",
		PermissionKind:      "session",
		Audience:            AudienceOwnedSession,
		HasRequirementID:    true,
		HasRequirementState: true,
		HasReason:           true,
		KeptWithSession:     true,
	},
	"verification_started": {
		Kind:            "verification_started",
		PermissionKind:  "session",
		Audience:        AudienceOwnedSession,
		HasTaskID:       true,
		KeptWithSession: true,
	},
	"verification_recorded": {
		Kind:            "verification_recorded",
		PermissionKind:  "session",
		Audience:        AudienceOwnedSession,
		HasTaskID:       true,
		HasTaskOutcome:  true,
		HasReason:       true,
		KeptWithSession: true,
	},
	"objective_decided": {
		Kind:                "objective_decided",
		PermissionKind:      "session",
		Audience:            AudienceOwnedSession,
		HasTaskID:           true,
		TaskIDOptional:      true, // a check given up with its item has no verification
		HasRequirementID:    true,
		HasRequirementState: true,
		HasReason:           true,
		KeptWithSession:     true,
	},
}

// LookupEventKind returns the catalog specification for kind.
func LookupEventKind(kind string) (EventKindSpec, bool) {
	spec, ok := eventCatalog[strings.TrimSpace(kind)]
	return spec, ok
}

// EventKindSpecs returns a copy of the closed event catalog specifications.
func EventKindSpecs() map[string]EventKindSpec {
	out := make(map[string]EventKindSpec, len(eventCatalog))
	for k, v := range eventCatalog {
		out[k] = v
	}
	return out
}

// CatalogPermissionKinds returns the sorted distinct permission kinds declared
// across eventCatalog. Nothing hand-enumerates permission subsets.
func CatalogPermissionKinds() []string {
	seen := map[string]bool{}
	var out []string
	for _, spec := range eventCatalog {
		pk := strings.TrimSpace(spec.PermissionKind)
		if pk != "" && !seen[pk] {
			seen[pk] = true
			out = append(out, pk)
		}
	}
	sortStrings(out)
	return out
}

// CanonicalBasis derives the canonical sorted basis key and permitted kind list
// from EventCatalog for a caller's permission predicate. Returns ("", nil) when
// no catalog event permission kind is allowed.
func CanonicalBasis(allowed func(permKind string) bool) (string, []string) {
	var perms []string
	for _, pk := range CatalogPermissionKinds() {
		if allowed == nil || allowed(pk) {
			perms = append(perms, pk)
		}
	}
	if len(perms) == 0 {
		return "", nil
	}
	return strings.Join(perms, ","), perms
}

// CatalogPermissionBases returns every non-empty canonical permission basis
// derived dynamically from CatalogPermissionKinds so all effective reader
// visibility projections are materialized and maintained deterministically
// without hand-enumerated subsets.
func CatalogPermissionBases() []string {
	kinds := CatalogPermissionKinds()
	n := len(kinds)
	if n == 0 {
		return nil
	}
	total := (1 << n) - 1
	out := make([]string, 0, total)
	for mask := 1; mask <= total; mask++ {
		var parts []string
		for i := 0; i < n; i++ {
			if mask&(1<<i) != 0 {
				parts = append(parts, kinds[i])
			}
		}
		out = append(out, strings.Join(parts, ","))
	}
	sortStrings(out)
	return out
}

func basisContainsPermission(basisKey, permKind string) bool {
	for _, part := range strings.Split(basisKey, ",") {
		if strings.TrimSpace(part) == permKind {
			return true
		}
	}
	return false
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
