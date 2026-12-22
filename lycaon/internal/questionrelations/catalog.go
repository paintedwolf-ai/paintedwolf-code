// Package questionrelations implements the computed-at-read question relations
// (tasks, events, requirements), their detail relations (worker_details,
// scan_details, decision_details), and the wall-clock time relations
// (elapsed, calendar).
package questionrelations

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/recordrelations"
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

// TaskOutcomePrecedence orders outcomes from worst to best for aggregates.
var TaskOutcomePrecedence = []TaskOutcome{
	OutcomeLost,
	OutcomeFailed,
	OutcomeNotRun,
	OutcomeCanceled,
	OutcomePartial,
	OutcomeSuperseded,
	OutcomeSucceeded,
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

// RequirementStatePrecedence orders non-void requirement states worst first.
var RequirementStatePrecedence = []RequirementState{
	ReqBlocked,
	ReqUnknown,
	ReqOpen,
	ReqMet,
}

// TaskKindSpec declares catalog facts for one tasks.kind value.
type TaskKindSpec struct {
	Kind            string
	PermissionKind  recordrelations.Kind
	Roles           []string
	HasAccounting   bool
	DeclaredInputs  []string
	DetailRelation  recordrelations.Name
	AggregateParent bool
}

// RequirementKindSpec declares catalog facts for one requirements.kind value.
type RequirementKindSpec struct {
	Kind            string
	PermissionKind  recordrelations.Kind
	Roles           []string
	DeclaredInputs  []string
	DetailRelation  recordrelations.Name
	AggregateParent bool
	EmptyReason     string
}

// EventKindSpec declares catalog facts for one events.kind value.
type EventKindSpec struct {
	Kind                string
	PermissionKind      recordrelations.Kind
	HasTaskID           bool
	HasRequirementID    bool
	HasTaskOutcome      bool
	HasRequirementState bool
	HasReason           bool
	SinceOpenTarget     string // requirement kind when --since open applies
}

// HostPlanSpec declares a host-registered subscription in SQL grammar.
type HostPlanSpec struct {
	Name  string
	Mode  string
	Query string
}

// TaskKinds holds the catalog-owned task kind specifications.
var TaskKinds = map[string]TaskKindSpec{
	"worker": {
		Kind:           "worker",
		PermissionKind: recordrelations.CoordinationKind,
		Roles:          []string{"coordinator", "worker"},
		HasAccounting:  true,
		DeclaredInputs: []string{"worker_jobs", "worker_rounds", "worker_results", "worker_result_dispositions"},
		DetailRelation: recordrelations.WorkerDetails,
	},
	"scan": {
		Kind:           "scan",
		PermissionKind: recordrelations.SessionKind,
		Roles:          []string{"coordinator", "worker"},
		HasAccounting:  false,
		DeclaredInputs: []string{"code_scans", "session_scan_bindings"},
		DetailRelation: recordrelations.ScanDetails,
	},
}

// RequirementKinds holds the catalog-owned requirement kind specifications.
var RequirementKinds = map[string]RequirementKindSpec{
	"workers_idle": {
		Kind:           "workers_idle",
		PermissionKind: recordrelations.CoordinationKind,
		Roles:          []string{"coordinator"},
		DeclaredInputs: []string{"worker_jobs", "worker_outcome_deliveries"},
	},
	"scans_settled": {
		Kind:           "scans_settled",
		PermissionKind: recordrelations.SessionKind,
		Roles:          []string{"coordinator", "worker"},
		DeclaredInputs: []string{"code_scans", "session_scan_bindings"},
	},
	"user_input": {
		Kind:           "user_input",
		PermissionKind: recordrelations.CoordinationKind,
		Roles:          []string{"coordinator"},
		DeclaredInputs: []string{"pending_user_input"},
	},
	"decision": {
		Kind:           "decision",
		PermissionKind: recordrelations.CoordinationKind,
		Roles:          []string{"coordinator", "worker"},
		DeclaredInputs: []string{"worker_decision_log"},
		DetailRelation: recordrelations.DecisionDetails,
	},
	"promotion": {
		Kind:           "promotion",
		PermissionKind: recordrelations.CoordinationKind,
		Roles:          []string{"coordinator"},
		DeclaredInputs: []string{"worker_jobs", "worker_result_dispositions"},
	},
}

// EventKinds holds the catalog-owned event kind specifications.
var EventKinds = map[string]EventKindSpec{
	"worker_finished": {
		Kind:           "worker_finished",
		PermissionKind: recordrelations.CoordinationKind,
		HasTaskID:      true,
		HasTaskOutcome: true,
	},
	"leg_finished": {
		Kind:           "leg_finished",
		PermissionKind: recordrelations.CoordinationKind,
		HasTaskID:      true,
	},
	"notice": {
		Kind:           "notice",
		PermissionKind: recordrelations.CoordinationKind,
		HasTaskID:      true,
	},
	"message": {
		Kind:           "message",
		PermissionKind: recordrelations.CoordinationKind,
		HasTaskID:      true,
	},
	"decision_opened": {
		Kind:                "decision_opened",
		PermissionKind:      recordrelations.CoordinationKind,
		HasTaskID:           true,
		HasRequirementID:    true,
		HasRequirementState: true,
		SinceOpenTarget:     "decision",
	},
	"worker_blocked": {
		Kind:                "worker_blocked",
		PermissionKind:      recordrelations.CoordinationKind,
		HasTaskID:           true,
		HasRequirementID:    true,
		HasRequirementState: true,
	},
	"result_published": {
		Kind:           "result_published",
		PermissionKind: recordrelations.CoordinationKind,
		HasTaskID:      true,
	},
	"promotion_opened": {
		Kind:                "promotion_opened",
		PermissionKind:      recordrelations.CoordinationKind,
		HasTaskID:           true,
		HasRequirementID:    true,
		HasRequirementState: true,
	},
	"scan_finished": {
		Kind:           "scan_finished",
		PermissionKind: recordrelations.SessionKind,
		HasTaskID:      true,
		HasTaskOutcome: true,
	},
}

// HostPlans lists the catalog-owned host plans.
var HostPlans = []HostPlanSpec{
	{
		Name:  "promotion_pending",
		Mode:  "satisfied",
		Query: "SELECT subject AS overlay_id FROM requirements WHERE kind = 'promotion' AND state = 'open'",
	},
}

// TaskMapping is the result of mapping a host status into tasks columns.
type TaskMapping struct {
	State    TaskState
	SubState string
	Outcome  TaskOutcome
}

// MapWorkerStatus maps a worker job/summary status to its catalog task state,
// distinct sub_state, and terminal outcome (empty when non-terminal).
func MapWorkerStatus(status string) (TaskMapping, error) {
	switch strings.TrimSpace(status) {
	case "pending":
		return TaskMapping{State: TaskQueued, SubState: "pending"}, nil
	case string(api.WorkerSummaryStatusOpen):
		return TaskMapping{State: TaskQueued, SubState: "open"}, nil
	case "running":
		return TaskMapping{State: TaskRunning, SubState: "running"}, nil
	case "waiting":
		return TaskMapping{State: TaskWaiting, SubState: "waiting"}, nil
	case string(api.WorkerSummaryStatusHeld):
		return TaskMapping{State: TaskWaiting, SubState: "held"}, nil
	case string(api.WorkerSummaryStatusNeedsDecision):
		return TaskMapping{State: TaskWaiting, SubState: "parked"}, nil
	case string(api.WorkerSummaryStatusComplete), "completed":
		return TaskMapping{State: TaskDone, SubState: "complete", Outcome: OutcomeSucceeded}, nil
	case string(api.WorkerSummaryStatusPartial):
		return TaskMapping{State: TaskDone, SubState: "partial", Outcome: OutcomePartial}, nil
	case string(api.WorkerSummaryStatusFailed):
		return TaskMapping{State: TaskDone, SubState: "failed", Outcome: OutcomeFailed}, nil
	case string(api.WorkerSummaryStatusCanceled):
		return TaskMapping{State: TaskDone, SubState: "canceled", Outcome: OutcomeCanceled}, nil
	default:
		return TaskMapping{}, fmt.Errorf("unknown worker status %q", status)
	}
}

// MapScanStatus maps an api.CodeScanStatus to its catalog task state, distinct
// sub_state, and terminal outcome (empty when non-terminal).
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
		return TaskMapping{}, fmt.Errorf("unknown scan status %q", status)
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

// TaskKindHasAccounting reports whether the named task kind has a catalog
// accounting source. A subscription predicate reading tasks.accounted for any
// other kind is refused with column_not_applicable.
func TaskKindHasAccounting(kind string) bool {
	spec, ok := TaskKinds[strings.TrimSpace(kind)]
	return ok && spec.HasAccounting
}
