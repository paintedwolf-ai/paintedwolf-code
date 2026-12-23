package questionledgers

import (
	"fmt"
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

// taskOutcomePrecedence orders outcomes from worst to best for aggregates.
var taskOutcomePrecedence = []TaskOutcome{
	OutcomeLost,
	OutcomeFailed,
	OutcomeNotRun,
	OutcomeCanceled,
	OutcomePartial,
	OutcomeSuperseded,
	OutcomeSucceeded,
}

// TaskOutcomePrecedence returns a copy of the outcome precedence order from
// worst to best for aggregates.
func TaskOutcomePrecedence() []TaskOutcome {
	out := make([]TaskOutcome, len(taskOutcomePrecedence))
	copy(out, taskOutcomePrecedence)
	return out
}

// ValidTaskOutcome reports whether o is in the closed tasks.outcome vocabulary.
func ValidTaskOutcome(o string) bool {
	for _, candidate := range taskOutcomePrecedence {
		if string(candidate) == o {
			return true
		}
	}
	return false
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

// requirementStatePrecedence orders non-void requirement states worst first.
var requirementStatePrecedence = []RequirementState{
	ReqBlocked,
	ReqUnknown,
	ReqOpen,
	ReqMet,
}

// RequirementStatePrecedence returns a copy of the non-void requirement state
// precedence order, worst first.
func RequirementStatePrecedence() []RequirementState {
	out := make([]RequirementState, len(requirementStatePrecedence))
	copy(out, requirementStatePrecedence)
	return out
}

// ValidRequirementState reports whether s is in the closed requirements.state
// vocabulary.
func ValidRequirementState(s string) bool {
	switch RequirementState(s) {
	case ReqBlocked, ReqUnknown, ReqOpen, ReqMet, ReqVoid:
		return true
	default:
		return false
	}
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
	HasRequirementID    bool
	HasTaskOutcome      bool
	HasRequirementState bool
	HasReason           bool
	IsVerification      bool
	SinceOpenTarget     string
}

// eventCatalog is the single authoritative catalog of closed event kinds,
// shared by AppendEventTx and ReadEvents.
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
	"gate_accepted": {
		Kind:                "gate_accepted",
		PermissionKind:      "session",
		Audience:            AudienceOwnedSession,
		HasRequirementID:    true,
		HasRequirementState: true,
	},
	"gate_withdrawn": {
		Kind:                "gate_withdrawn",
		PermissionKind:      "session",
		Audience:            AudienceOwnedSession,
		HasRequirementID:    true,
		HasRequirementState: true,
		HasReason:           true,
	},
	"objective_declared": {
		Kind:                "objective_declared",
		PermissionKind:      "session",
		Audience:            AudienceOwnedSession,
		HasRequirementID:    true,
		HasRequirementState: true,
		IsVerification:      true,
	},
	"verification_recorded": {
		Kind:           "verification_recorded",
		PermissionKind: "session",
		Audience:       AudienceOwnedSession,
		IsVerification: true,
	},
	"objective_decided": {
		Kind:                "objective_decided",
		PermissionKind:      "session",
		Audience:            AudienceOwnedSession,
		HasRequirementID:    true,
		HasRequirementState: true,
		HasReason:           true,
		IsVerification:      true,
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
