package vocabulary

import (
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/policycode"
)

// OrchestrationComplete is the leaf a terminal phase completes on; entering
// the phase stamps it.
const OrchestrationComplete = "orchestration_complete"

// Properties are the host behaviours a declared leaf carries. The zero value
// is a leaf with none.
type Properties struct {
	// Evidence is the gate type whose passing record the leaf stands for.
	Evidence evidence.GateType
	// BindsTopologyStage means a phase gating on the leaf must declare
	// bind_topology_stage.
	BindsTopologyStage bool
	// DeliversReport means the phase gating on the leaf delivers the run's
	// report and takes the manifest's report retries.
	DeliversReport bool
	// ConsumesBlueprint means the leaf reads the run's blueprint.
	ConsumesBlueprint bool
	// Reads is every host source that can change the leaf's answer. A source
	// left out would leave a wait on the leaf asleep after the source changes.
	Reads Reads
}

const (
	securityReads = ReadsScannerSettings | ReadsScans | ReadsEvidence
	deliveryReads = ReadsPlanProgress | securityReads
	evidenceReads = ReadsSourceCheck | ReadsPlanProgress | securityReads
)

// leafProperties keys on declaration ids; a family is keyed by its "prefix:*" id.
var leafProperties = map[string]Properties{
	policycode.ApprovalDenied.String(): {Reads: ReadsApprovals},
	"baseline_scan_complete":           {Reads: ReadsScans | ReadsSourceSnapshot},
	"blueprint_materialized":           {ConsumesBlueprint: true, Reads: ReadsBlueprint},
	"breaking_missing":                 {Reads: ReadsBlueprint},
	"child_run_complete":               {Reads: ReadsChildRun},
	"child_run_failed":                 {Reads: ReadsChildRun},
	"closeout_gates_passed":            {Evidence: evidence.GateTypeVerify, Reads: deliveryReads | ReadsSourceCheck},
	"delegation_closeout_complete":     {Reads: ReadsPlanProgress},
	"delivery_gates_passed":            {Reads: deliveryReads | ReadsDeliveryReport},
	"evidence_missing:*":               {Reads: evidenceReads},
	"evidence_passed:*":                {Reads: evidenceReads},
	"gate_passed:*":                    {Reads: deliveryReads | ReadsSourceCheck},
	"handoff_not_ready":                {Reads: ReadsBlueprint},
	"human_approval":                   {Reads: ReadsBlueprint},
	"implement_workflow_ready":         {Reads: ReadsBlueprint},
	"lint_gate_passed":                 {Reads: ReadsScans | ReadsSourceSnapshot},
	"no_critical_findings":             {Reads: ReadsScannerSettings | ReadsScans},
	"obligation_settled:*":             {Reads: ReadsObligation},
	"options_selection_valid":          {ConsumesBlueprint: true, Reads: ReadsBlueprint},
	"plan_awaiting_approval":           {Reads: ReadsBlueprint},
	"plan_not_approved":                {Reads: ReadsBlueprint},
	"plan_stub_valid":                  {ConsumesBlueprint: true, Reads: ReadsBlueprint},
	"required_scans_enqueued":          {Reads: ReadsScans},
	"research_required":                {Reads: ReadsBlueprint},
	"research_satisfied":               {Reads: ReadsBlueprint},
	"review_depth_missing":             {Reads: ReadsBlueprint},
	"scan_pending":                     {Reads: ReadsScans},
	"scan_stale":                       {Reads: securityReads},
	"scope_missing":                    {Reads: ReadsBlueprint},
	"security_evidence_fresh":          {Reads: securityReads},
	"stub_invalid":                     {Reads: ReadsBlueprint},
	"stub_valid":                       {Reads: ReadsBlueprint},
	"topology_report_delivered":        {DeliversReport: true},
	"topology_stage_complete":          {BindsTopologyStage: true},
	"worker_cycle_ready":               {Reads: ReadsWorkers},
}

// PropertiesOf returns the declared properties of a vocabulary id, resolving
// a parameterized id to its family.
func PropertiesOf(id string) Properties {
	id = strings.TrimSpace(id)
	if prefix, arg, ok := strings.Cut(id, ":"); ok && arg != "" {
		id = prefix + ":*"
	}
	return leafProperties[id]
}
