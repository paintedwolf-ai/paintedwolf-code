package promptcache

import (
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/pkg/api"
)

// SourceClassification pins the expected tier, lifetime, activation fixture,
// and exercising workload/fixture for one dynamically discovered or emitted source.
type SourceClassification struct {
	Tier              string // standing, history, tail, utility, oar_guard, oar_occurrence
	Lifetime          string // session_stable, phase_scoped, turn_volatile, per_occurrence, per_dispatch
	ActivationFixture string
	ExercisedBy       string
}

// assemblyEmissionClassifications is keyed to actual SourceIDs emitted by
// assembly.BuildPromptProvenance (standing, history, and volatile tail blocks).
var assemblyEmissionClassifications = map[string]SourceClassification{
	"standing:system_prompt":         {Tier: "standing", Lifetime: "phase_scoped", ActivationFixture: "fixture:standing_system_prompt", ExercisedBy: "implementation_long"},
	"standing:host-tool-procedures":  {Tier: "standing", Lifetime: "phase_scoped", ActivationFixture: "fixture:host_tool_procedures", ExercisedBy: "implementation_long"},
	"standing:host-skill-procedure":  {Tier: "standing", Lifetime: "phase_scoped", ActivationFixture: "fixture:host_skill_procedure", ExercisedBy: "implementation_long"},
	"standing:host-skill-pointer":    {Tier: "standing", Lifetime: "phase_scoped", ActivationFixture: "fixture:host_skill_pointer", ExercisedBy: "implementation_long"},
	"standing:agents_md":             {Tier: "standing", Lifetime: "session_stable", ActivationFixture: "fixture:root_agents_md", ExercisedBy: "implementation_long"},
	"history:agents_md":              {Tier: "history", Lifetime: "session_stable", ActivationFixture: "fixture:root_agents_md", ExercisedBy: "implementation_long"},
	"tail:host-turn-state":           {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:host_turn_state", ExercisedBy: "implementation_long"},
	"tail:host-pack-board":           {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:host_pack_board", ExercisedBy: "implementation_long"},
	"tail:nested_agents_md_policies": {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:nested_agents_md_read", ExercisedBy: "implementation_long"},
	"tail:mode_transition_inject":    {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:mode_transition_notice", ExercisedBy: "implementation_long"},
	"tail:command_jobs_inject":       {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:parked_command_job", ExercisedBy: "implementation_long"},
	"tail:worker_round_inject":       {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:worker_round_status", ExercisedBy: "worker_fanout"},
	"tail:worker_messages_inject":    {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:worker_messages_delivery", ExercisedBy: "worker_fanout"},
	"tail:watch_delivery_inject":     {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:watch_delivery_event", ExercisedBy: "implementation_long"},
	"tail:synthesis_evidence_inject": {Tier: "tail", Lifetime: "phase_scoped", ActivationFixture: "fixture:synthesis_evidence_digest", ExercisedBy: "worker_fanout"},
	"tail:turn_state_inject":         {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:turn_state_inject", ExercisedBy: "implementation_long"},
	"tail:coordinator_run_inject":    {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:coordinator_run_inject", ExercisedBy: "implementation_long"},
	"tail:worker_board_inject":       {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:worker_board_inject", ExercisedBy: "worker_fanout"},
	"tail:worker_leg_inject":         {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:worker_leg_inject", ExercisedBy: "worker_fanout"},
	"tail:coordinator_board_inject":  {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:coordinator_board_inject", ExercisedBy: "implementation_long"},
	"tail:execution_state_inject":    {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:execution_state_inject", ExercisedBy: "implementation_long"},
	"tail:tool_procedures_inject":    {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:tool_procedures_inject", ExercisedBy: "implementation_long"},
	"tail:completion_cue_inject":     {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:completion_cue_inject", ExercisedBy: "review_short"},
	"tail:policy_feedback_inject":    {Tier: "tail", Lifetime: "turn_volatile", ActivationFixture: "fixture:policy_feedback_inject", ExercisedBy: "single_step:policy_feedback"},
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
	modelcall.ProducerCommitDraft:               {Tier: "utility", Lifetime: "per_dispatch", ActivationFixture: "fixture:commit_message_draft", ExercisedBy: "single_step:commit_draft"},
	modelcall.ProducerVerifyDetect:              {Tier: "utility", Lifetime: "per_dispatch", ActivationFixture: "fixture:verify_command_detection", ExercisedBy: "single_step:verify_detect"},
}

// ClassifyOARFact derives the independent classification for one OAR
// catalogue or occurrence fact by reusing OAR's own registry metadata.
func ClassifyOARFact(info oar.FactInfo, isOccurrence bool) (SourceClassification, error) {
	if info.Name == "" || info.Type == "" {
		return SourceClassification{}, fmt.Errorf("incomplete OAR fact metadata: %+v", info)
	}
	if isOccurrence {
		return SourceClassification{
			Tier:              "oar_occurrence",
			Lifetime:          "per_occurrence",
			ActivationFixture: "fixture:oar_occurrence:" + info.Name,
			ExercisedBy:       "single_step:oar_occurrence",
		}, nil
	}
	tier := "oar_guard"
	lifetime := "phase_scoped"
	if info.Class == oar.FactClassStructural {
		lifetime = "turn_volatile"
	}
	return SourceClassification{
		Tier:              tier,
		Lifetime:          lifetime,
		ActivationFixture: "fixture:oar_fact:" + info.Name,
		ExercisedBy:       "implementation_long",
	}, nil
}

func canonicalAssemblySourceID(sourceID string, msg *api.Message) (string, bool) {
	if _, ok := assemblyEmissionClassifications[sourceID]; ok {
		return sourceID, true
	}
	if strings.HasPrefix(sourceID, "standing:host-agent-policy-") {
		return "standing:agents_md", true
	}
	if strings.HasPrefix(sourceID, "history:host-agent-policy-") {
		return "history:agents_md", true
	}
	if strings.HasPrefix(sourceID, "tail:host-source-changes-") || strings.HasPrefix(sourceID, "tail:host-view-context-") {
		return "tail:turn_state_inject", true
	}
	// Anonymous tail system blocks (no message ID) are recognized ONLY by their
	// own host-authored markers; an unknown ID-less block remains undeclared.
	if msg != nil && strings.HasPrefix(sourceID, "tail:system:") {
		switch {
		case len(msg.ContentParts) > 0 && msg.ContentParts[0].Source == api.ContentSourceExecutionState:
			return "tail:execution_state_inject", true
		case strings.Contains(msg.Content, "<!-- lycaon-workflow-runtime:v1 -->"):
			return "tail:coordinator_run_inject", true
		case strings.Contains(msg.Content, "<!-- lycaon-implement-spawn:v1 -->"):
			return "tail:coordinator_board_inject", true
		}
	}
	return "", false
}

// VerifyEmittedAssemblyRequests checks every non-history source emitted on real
// CompletionRequests against assemblyEmissionClassifications, recognizing known
// ID-less host blocks only by their own markers and rejecting any unknown block.
func VerifyEmittedAssemblyRequests(baseline, mutated modelcall.CompletionRequest, exercisedIDs map[string]bool) error {
	return verifyEmittedAssembly(baseline.Provenance, baseline.Messages, mutated.Provenance, mutated.Messages, exercisedIDs)
}

// VerifyEmittedAssemblySources checks every non-history source emitted by
// assembly.BuildPromptProvenance against assemblyEmissionClassifications and
// verifies both expected final placement (tier) and observed value change.
func VerifyEmittedAssemblySources(baseline, mutated *modelcall.PromptProvenance, exercisedIDs map[string]bool) error {
	return verifyEmittedAssembly(baseline, nil, mutated, nil, exercisedIDs)
}

func verifyEmittedAssembly(
	baseline *modelcall.PromptProvenance,
	baseMsgs []api.Message,
	mutated *modelcall.PromptProvenance,
	mutMsgs []api.Message,
	exercisedIDs map[string]bool,
) error {
	if baseline == nil || mutated == nil {
		return fmt.Errorf("nil provenance")
	}
	msgAt := func(msgs []api.Message, idx int) *api.Message {
		if idx >= 0 && idx < len(msgs) {
			return &msgs[idx]
		}
		return nil
	}
	baseByID := make(map[string]modelcall.PromptSourceEntry, len(baseline.Sources))
	for _, s := range baseline.Sources {
		if canon, ok := canonicalAssemblySourceID(s.SourceID, msgAt(baseMsgs, s.MessageIndex)); ok {
			baseByID[canon] = s
		} else {
			baseByID[s.SourceID] = s
		}
	}
	mutByID := make(map[string]modelcall.PromptSourceEntry, len(mutated.Sources))
	for _, s := range mutated.Sources {
		if s.Tier == modelcall.PromptSourceTierTools {
			continue
		}
		if s.Tier == modelcall.PromptSourceTierHistory && !strings.HasPrefix(s.SourceID, "history:host-agent-policy-") {
			continue
		}
		canon, declared := canonicalAssemblySourceID(s.SourceID, msgAt(mutMsgs, s.MessageIndex))
		if !declared {
			return fmt.Errorf("undeclared assembly emission %q (tier=%s)", s.SourceID, s.Tier)
		}
		cls := assemblyEmissionClassifications[canon]
		if string(s.Tier) != cls.Tier {
			return fmt.Errorf("source %q placed in tier %q, expected %q", s.SourceID, s.Tier, cls.Tier)
		}
		mutByID[canon] = s
	}
	var ids []string
	for id, want := range exercisedIDs {
		if want {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	for _, id := range ids {
		cls, declared := assemblyEmissionClassifications[id]
		if !declared {
			return fmt.Errorf("undeclared exercised source %q", id)
		}
		cur, present := mutByID[id]
		if !present {
			return fmt.Errorf("exercised source %q was not emitted in mutated provenance", id)
		}
		if string(cur.Tier) != cls.Tier {
			return fmt.Errorf("exercised source %q placed in tier %q, expected %q", id, cur.Tier, cls.Tier)
		}
		if cur.ContentDigest == ([32]byte{}) {
			return fmt.Errorf("exercised source %q emitted empty content digest", id)
		}
		if prev, existed := baseByID[id]; existed && prev.ContentDigest == cur.ContentDigest {
			return fmt.Errorf("disabled activation fixture for %q: no observed value change", id)
		}
	}
	return nil
}
