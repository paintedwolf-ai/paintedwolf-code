package promptcache

import (
	"fmt"

	"github.com/lycaon/lycaon/internal/coordinator/assembly"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/oar"
)

// SourceClassification pins the expected tier, lifetime, activation fixture,
// and exercising workload/fixture for one dynamically discovered registry member.
type SourceClassification struct {
	Tier              string // standing, history, tail, utility, cutoff, oar_guard, oar_occurrence
	Lifetime          string // session_stable, phase_scoped, turn_volatile, per_occurrence, per_dispatch
	ActivationFixture string
	ExercisedBy       string
}

var standingPromptFieldClassifications = map[string]SourceClassification{
	"PromptRevision":          {Tier: "standing", Lifetime: "session_stable", ActivationFixture: "fixture:prompt_revision_bump", ExercisedBy: "restart_mid_session"},
	"Profile.SurfaceID":       {Tier: "standing", Lifetime: "phase_scoped", ActivationFixture: "fixture:surface_transition", ExercisedBy: "implementation_long"},
	"Profile.SurfaceTemplate": {Tier: "standing", Lifetime: "phase_scoped", ActivationFixture: "fixture:surface_template_override", ExercisedBy: "review_short"},
	"Profile.ModeRefs":        {Tier: "standing", Lifetime: "phase_scoped", ActivationFixture: "fixture:mode_refs_change", ExercisedBy: "implementation_long"},
	"Vars":                    {Tier: "standing", Lifetime: "session_stable", ActivationFixture: "fixture:standing_vars_change", ExercisedBy: "implementation_long"},
	"RootCount":               {Tier: "standing", Lifetime: "session_stable", ActivationFixture: "fixture:multi_root_workspace", ExercisedBy: "worker_fanout"},
	"EffectiveAgents":         {Tier: "standing", Lifetime: "phase_scoped", ActivationFixture: "fixture:worker_roster_change", ExercisedBy: "worker_fanout"},
	"WebSearchEnabled":        {Tier: "standing", Lifetime: "session_stable", ActivationFixture: "fixture:web_search_toggle", ExercisedBy: "review_short"},
	"LoadedTools":             {Tier: "standing", Lifetime: "phase_scoped", ActivationFixture: "fixture:deferred_tool_load", ExercisedBy: "implementation_long"},
	"ExecutionMode":           {Tier: "standing", Lifetime: "phase_scoped", ActivationFixture: "fixture:execution_mode_family_change", ExercisedBy: "implementation_long"},
	"VerifyCommand":           {Tier: "standing", Lifetime: "session_stable", ActivationFixture: "fixture:verify_command_detected", ExercisedBy: "implementation_long"},
	"DirectWorkReturns":       {Tier: "standing", Lifetime: "phase_scoped", ActivationFixture: "fixture:direct_work_returns_toggle", ExercisedBy: "worker_fanout"},
	"SiblingsInFlight":        {Tier: "standing", Lifetime: "phase_scoped", ActivationFixture: "fixture:siblings_in_flight_count", ExercisedBy: "worker_fanout"},
	"ReaderFingerprint":       {Tier: "standing", Lifetime: "phase_scoped", ActivationFixture: "fixture:reader_fingerprint_change", ExercisedBy: "implementation_long"},
	"CustomTemplates":         {Tier: "standing", Lifetime: "session_stable", ActivationFixture: "fixture:custom_overlay_template", ExercisedBy: "single_step:custom_templates"},
}

var surfaceFactClassifications = map[string]SourceClassification{
	surface.FactHasComposeDraft:                       {Tier: "standing", Lifetime: "turn_volatile", ActivationFixture: "fixture:compose_draft_present", ExercisedBy: "single_step:compose_draft"},
	surface.FactManifestBoundSurface:                  {Tier: "standing", Lifetime: "phase_scoped", ActivationFixture: "fixture:manifest_bound_surface", ExercisedBy: "implementation_long"},
	surface.FactOverlayPromotePending:                 {Tier: "standing", Lifetime: "phase_scoped", ActivationFixture: "fixture:overlay_promote_pending", ExercisedBy: "worker_fanout"},
	surface.FactChildSubroutineBlocksInvestigate:      {Tier: "standing", Lifetime: "phase_scoped", ActivationFixture: "fixture:child_subroutine_block", ExercisedBy: "worker_fanout"},
	surface.FactWorkflowDeclaredMode:                  {Tier: "standing", Lifetime: "session_stable", ActivationFixture: "fixture:workflow_declared_mode", ExercisedBy: "implementation_long"},
	surface.FactInvestigateDefaultEligible:            {Tier: "standing", Lifetime: "phase_scoped", ActivationFixture: "fixture:investigate_eligible", ExercisedBy: "implementation_long"},
	surface.FactInvestigateHardBlock:                  {Tier: "standing", Lifetime: "phase_scoped", ActivationFixture: "fixture:investigate_hard_block", ExercisedBy: "single_step:investigate_block"},
	surface.FactWorkersInFlight:                       {Tier: "standing", Lifetime: "phase_scoped", ActivationFixture: "fixture:workers_in_flight", ExercisedBy: "worker_fanout"},
	surface.FactWorkersDelivered:                      {Tier: "standing", Lifetime: "phase_scoped", ActivationFixture: "fixture:workers_delivered", ExercisedBy: "worker_fanout"},
	surface.FactHostCycleTurn:                         {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:host_cycle_turn", ExercisedBy: "implementation_long"},
	surface.FactWorkerTaskFinishedTurn:                {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:worker_task_finished", ExercisedBy: "worker_fanout"},
	surface.FactHostLoopWakeTurn:                      {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:host_loop_wake", ExercisedBy: "implementation_long"},
	surface.FactOpenRepairSinceUserIntent:             {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:open_repair_since_intent", ExercisedBy: "single_step:citation_repair"},
	surface.FactBatchReadyForSynthesis:                {Tier: "standing", Lifetime: "phase_scoped", ActivationFixture: "fixture:batch_ready_synthesis", ExercisedBy: "worker_fanout"},
	surface.FactWrapupGatesLoaded:                     {Tier: "standing", Lifetime: "phase_scoped", ActivationFixture: "fixture:wrapup_gates_loaded", ExercisedBy: "implementation_long"},
	surface.FactVerifyUnverified:                      {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:verify_unverified", ExercisedBy: "implementation_long"},
	surface.FactVisibleUserTurn:                       {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:visible_user_turn", ExercisedBy: "review_short"},
	surface.FactPosture:                               {Tier: "standing", Lifetime: "session_stable", ActivationFixture: "fixture:posture_build_vs_ask", ExercisedBy: "review_short"},
	surface.FactMode:                                  {Tier: "standing", Lifetime: "session_stable", ActivationFixture: "fixture:mode_implement_vs_ask", ExercisedBy: "review_short"},
	surface.FactProgressHasOpenSteps:                  {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:progress_open_steps", ExercisedBy: "implementation_long"},
	surface.FactProgressMissing:                       {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:progress_missing", ExercisedBy: "single_step:progress_missing"},
	surface.FactProgressGatedToolAttemptedSinceIntent: {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:progress_gated_attempt", ExercisedBy: "single_step:progress_gated"},
	surface.FactPhaseHostHeld:                         {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:phase_host_held", ExercisedBy: "implementation_long"},
}

var tailProducerClassifications = map[assembly.TailProducerID]SourceClassification{
	assembly.TailProducerNestedAgentsMD:    {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:nested_agents_md_read", ExercisedBy: "implementation_long"},
	assembly.TailProducerModeTransition:    {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:mode_transition_notice", ExercisedBy: "implementation_long"},
	assembly.TailProducerCommandJobs:       {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:parked_command_job", ExercisedBy: "implementation_long"},
	assembly.TailProducerWorkerRound:       {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:worker_round_status", ExercisedBy: "worker_fanout"},
	assembly.TailProducerWorkerMessages:    {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:worker_messages_delivery", ExercisedBy: "worker_fanout"},
	assembly.TailProducerWatchDelivery:     {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:watch_delivery_event", ExercisedBy: "implementation_long"},
	assembly.TailProducerSynthesisEvidence: {Tier: "tail", Lifetime: "phase_scoped", ActivationFixture: "fixture:synthesis_evidence_digest", ExercisedBy: "worker_fanout"},
	assembly.TailProducerTurnState:         {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:turn_state_inject", ExercisedBy: "implementation_long"},
	assembly.TailProducerCoordinatorRun:    {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:coordinator_run_inject", ExercisedBy: "implementation_long"},
	assembly.TailProducerWorkerBoard:       {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:worker_board_inject", ExercisedBy: "worker_fanout"},
	assembly.TailProducerWorkerLeg:         {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:worker_leg_inject", ExercisedBy: "worker_fanout"},
	assembly.TailProducerCoordinatorBoard:  {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:coordinator_board_inject", ExercisedBy: "implementation_long"},
	assembly.TailProducerExecutionState:    {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:execution_state_inject", ExercisedBy: "implementation_long"},
	assembly.TailProducerToolProcedures:    {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:tool_procedures_inject", ExercisedBy: "implementation_long"},
	assembly.TailProducerCompletionCue:     {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:completion_cue_inject", ExercisedBy: "review_short"},
	assembly.TailProducerPolicyFeedback:    {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:policy_feedback_inject", ExercisedBy: "single_step:policy_feedback"},
}

var cutoffReasonClassifications = map[string]SourceClassification{
	"state_rebuilt":        {Tier: "cutoff", Lifetime: "per_dispatch", ActivationFixture: "fixture:restart_cutoff_rebuild", ExercisedBy: "restart_mid_session"},
	"view_changed":         {Tier: "cutoff", Lifetime: "per_dispatch", ActivationFixture: "fixture:compaction_generation_advance", ExercisedBy: "implementation_long"},
	"config_changed":       {Tier: "cutoff", Lifetime: "per_dispatch", ActivationFixture: "fixture:window_mode_config_change", ExercisedBy: "single_step:config_change"},
	"lineage_changed":      {Tier: "cutoff", Lifetime: "per_dispatch", ActivationFixture: "fixture:history_edit_or_rewind", ExercisedBy: "single_step:lineage_change"},
	"tail_advanced":        {Tier: "cutoff", Lifetime: "per_dispatch", ActivationFixture: "fixture:canonical_tail_bound_advance", ExercisedBy: "implementation_long"},
	"working_set_advanced": {Tier: "cutoff", Lifetime: "per_dispatch", ActivationFixture: "fixture:working_set_advance", ExercisedBy: "implementation_long"},
	"fit_advanced":         {Tier: "cutoff", Lifetime: "per_dispatch", ActivationFixture: "fixture:fit_pressure_advance", ExercisedBy: "implementation_long"},
}

var sessionProducerClassifications = map[modelcall.SessionProducerKind]SourceClassification{
	modelcall.ProducerCoordinator:               {Tier: "standing", Lifetime: "per_dispatch", ActivationFixture: "fixture:coordinator_turn", ExercisedBy: "implementation_long"},
	modelcall.ProducerWorker:                    {Tier: "standing", Lifetime: "per_dispatch", ActivationFixture: "fixture:worker_turn", ExercisedBy: "worker_fanout"},
	modelcall.ProducerCompactionInitial:         {Tier: "utility", Lifetime: "per_dispatch", ActivationFixture: "fixture:compaction_initial", ExercisedBy: "implementation_long"},
	modelcall.ProducerCompactionRetry:           {Tier: "utility", Lifetime: "per_dispatch", ActivationFixture: "fixture:compaction_retry_smaller_input", ExercisedBy: "implementation_long"},
	modelcall.ProducerCompactionChunk:           {Tier: "utility", Lifetime: "per_dispatch", ActivationFixture: "fixture:compaction_chunk_summary", ExercisedBy: "implementation_long"},
	modelcall.ProducerCompactionEnrichment:      {Tier: "utility", Lifetime: "per_dispatch", ActivationFixture: "fixture:compaction_late_enrichment", ExercisedBy: "implementation_long"},
	modelcall.ProducerFileBriefing:              {Tier: "utility", Lifetime: "per_dispatch", ActivationFixture: "fixture:file_briefing_request", ExercisedBy: "single_step:file_briefing"},
	modelcall.ProducerBriefingToolActivity:      {Tier: "utility", Lifetime: "per_dispatch", ActivationFixture: "fixture:briefing_tool_activity", ExercisedBy: "single_step:briefing_tool_activity"},
	modelcall.ProducerBriefingWorkerResult:      {Tier: "utility", Lifetime: "per_dispatch", ActivationFixture: "fixture:briefing_worker_result", ExercisedBy: "worker_fanout"},
	modelcall.ProducerBriefingSourceStep:        {Tier: "utility", Lifetime: "per_dispatch", ActivationFixture: "fixture:briefing_source_step", ExercisedBy: "single_step:briefing_source_step"},
	modelcall.ProducerBriefingApprovalRationale: {Tier: "utility", Lifetime: "per_dispatch", ActivationFixture: "fixture:briefing_approval_rationale", ExercisedBy: "single_step:briefing_approval_rationale"},
	modelcall.ProducerCurate:                    {Tier: "utility", Lifetime: "per_dispatch", ActivationFixture: "fixture:curate_snapshot", ExercisedBy: "implementation_long"},
	modelcall.ProducerSessionTitle:              {Tier: "utility", Lifetime: "per_dispatch", ActivationFixture: "fixture:session_title_naming", ExercisedBy: "review_short"},
	modelcall.ProducerProjectName:               {Tier: "utility", Lifetime: "per_dispatch", ActivationFixture: "fixture:project_name_naming", ExercisedBy: "single_step:project_name"},
	modelcall.ProducerWarmSeed:                  {Tier: "utility", Lifetime: "per_dispatch", ActivationFixture: "fixture:warm_seed_prediction", ExercisedBy: "implementation_long"},
	modelcall.ProducerRefresh:                   {Tier: "utility", Lifetime: "per_dispatch", ActivationFixture: "fixture:cache_refresh_eligible_park", ExercisedBy: "single_step:cache_refresh"},
}

// ClassifyOARFact derives the independent PC03 classification for one OAR
// catalogue or occurrence fact by reusing OAR's own registry metadata.
func ClassifyOARFact(info oar.FactInfo, isOccurrence bool) (SourceClassification, error) {
	if info.Name == "" || info.Type == "" {
		return SourceClassification{}, fmt.Errorf("incomplete OAR fact metadata: %+v", info)
	}
	if isOccurrence {
		return SourceClassification{
			Tier:              "oar_occurrence",
			Lifetime:          "per_occurrence",
			ActivationFixture: "oar_occurrence:" + info.Name,
			ExercisedBy:       "oar_conformance:occurrence_facts",
		}, nil
	}
	switch info.Class {
	case oar.FactClassStructural, oar.FactClassEngineCounter, oar.FactClassDetector:
		return SourceClassification{
			Tier:              "oar_guard",
			Lifetime:          "turn_volatile",
			ActivationFixture: fmt.Sprintf("oar_guard:%s:%s", info.Class, info.Name),
			ExercisedBy:       "oar_conformance:fact_catalogue",
		}, nil
	default:
		return SourceClassification{}, fmt.Errorf("unclassified OAR fact class %q for %q", info.Class, info.Name)
	}
}
