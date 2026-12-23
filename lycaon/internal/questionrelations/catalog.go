// Package questionrelations implements the computed-at-read question relations
// (tasks, events, requirements), their detail relations (worker_details,
// scan_details, decision_details), and the wall-clock time relations
// (elapsed, calendar).
package questionrelations

import (
	"strings"

	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/pkg/api"
)

// Shared vocabularies and mappings are owned by questionledgers so event
// writers and relation readers use one catalog definition.
type (
	TaskState        = questionledgers.TaskState
	TaskOutcome      = questionledgers.TaskOutcome
	RequirementState = questionledgers.RequirementState
	TaskMapping      = questionledgers.TaskMapping
)

const (
	TaskQueued  = questionledgers.TaskQueued
	TaskRunning = questionledgers.TaskRunning
	TaskWaiting = questionledgers.TaskWaiting
	TaskDone    = questionledgers.TaskDone

	OutcomeLost       = questionledgers.OutcomeLost
	OutcomeFailed     = questionledgers.OutcomeFailed
	OutcomeNotRun     = questionledgers.OutcomeNotRun
	OutcomeCanceled   = questionledgers.OutcomeCanceled
	OutcomePartial    = questionledgers.OutcomePartial
	OutcomeSuperseded = questionledgers.OutcomeSuperseded
	OutcomeSucceeded  = questionledgers.OutcomeSucceeded

	ReqBlocked = questionledgers.ReqBlocked
	ReqUnknown = questionledgers.ReqUnknown
	ReqOpen    = questionledgers.ReqOpen
	ReqMet     = questionledgers.ReqMet
	ReqVoid    = questionledgers.ReqVoid
)

// TaskOutcomePrecedence returns a copy of the task outcome precedence order.
func TaskOutcomePrecedence() []TaskOutcome {
	return questionledgers.TaskOutcomePrecedence()
}

// RequirementStatePrecedence returns a copy of the requirement state precedence order.
func RequirementStatePrecedence() []RequirementState {
	return questionledgers.RequirementStatePrecedence()
}

// MapWorkerStatus delegates to the shared catalog mapping in questionledgers.
func MapWorkerStatus(status string) (TaskMapping, error) {
	return questionledgers.MapWorkerStatus(status)
}

// MapScanStatus delegates to the shared catalog mapping in questionledgers.
func MapScanStatus(status api.CodeScanStatus) (TaskMapping, error) {
	return questionledgers.MapScanStatus(status)
}

// MapPromotionState delegates to the shared catalog mapping in questionledgers.
func MapPromotionState(mergeStatus, changeState string) (RequirementState, string, bool) {
	return questionledgers.MapPromotionState(mergeStatus, changeState)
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

// HostPlanSpec declares a host-registered subscription in SQL grammar.
type HostPlanSpec struct {
	Name  string
	Mode  string
	Query string
}

// taskKinds holds the catalog-owned task kind specifications.
var taskKinds = map[string]TaskKindSpec{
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

// requirementKinds holds the catalog-owned requirement kind specifications.
var requirementKinds = map[string]RequirementKindSpec{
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
	"dependency": {
		Kind:           "dependency",
		PermissionKind: recordrelations.CoordinationKind,
		Roles:          []string{"coordinator", "worker"},
		DeclaredInputs: []string{"worker_jobs", "worker_prerequisites", "worker_rounds", "worker_results"},
	},
}

// hostPlans lists the catalog-owned host plans.
var hostPlans = []HostPlanSpec{
	{
		Name:  "promotion_pending",
		Mode:  "satisfied",
		Query: "SELECT subject AS overlay_id FROM requirements WHERE kind = 'promotion' AND state = 'open'",
	},
}

// HostPlans returns a copy of the catalog-owned host plans.
func HostPlans() []HostPlanSpec {
	out := make([]HostPlanSpec, len(hostPlans))
	copy(out, hostPlans)
	return out
}

// TaskKindHasAccounting reports whether the named task kind has a catalog
// accounting source. A subscription predicate reading tasks.accounted for any
// other kind is refused with column_not_applicable.
func TaskKindHasAccounting(kind string) bool {
	spec, ok := taskKinds[strings.TrimSpace(kind)]
	return ok && spec.HasAccounting
}
