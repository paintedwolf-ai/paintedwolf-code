package observability

import "github.com/lycaon/lycaon/pkg/api"

// PrepPhase names a traced phase and the local preparation phase it presents
// while it holds foreground preparation. Phases are declared only here.
type PrepPhase struct {
	name  string
	local api.ActivityLocalPhase
}

// String returns the phase name recorded in traces.
func (p PrepPhase) String() string { return p.name }

// Local returns the activity phase shown while this phase blocks preparation.
func (p PrepPhase) Local() api.ActivityLocalPhase { return p.local }

var (
	PhaseTurnPreparation = PrepPhase{"turn_preparation", api.ActivityLocalPhaseTurnPreparation}

	PhaseMessageAssembly          = PrepPhase{"message_assembly", api.ActivityLocalPhaseMessageAssembly}
	PhaseAssemblyTurnFrame        = PrepPhase{"assembly_turn_frame", api.ActivityLocalPhaseMessageAssembly}
	PhaseAssemblyBoard            = PrepPhase{"assembly_board", api.ActivityLocalPhaseMessageAssembly}
	PhaseAssemblySystemPrefix     = PrepPhase{"assembly_system_prefix", api.ActivityLocalPhaseMessageAssembly}
	PhaseAssemblyPreHistoryInject = PrepPhase{"assembly_pre_history_injects", api.ActivityLocalPhaseMessageAssembly}
	PhaseAssemblyPolicyChain      = PrepPhase{"assembly_policy_chain", api.ActivityLocalPhaseMessageAssembly}
	PhaseAssemblyTailInjects      = PrepPhase{"assembly_tail_injects", api.ActivityLocalPhaseMessageAssembly}

	PhaseToolProjection   = PrepPhase{"tool_projection", api.ActivityLocalPhaseToolProjection}
	PhaseReaderProjection = PrepPhase{"reader_projection", api.ActivityLocalPhaseToolProjection}

	PhasePolicyBinding        = PrepPhase{"policy_binding", api.ActivityLocalPhasePolicyBinding}
	PhasePolicyBindingPrepare = PrepPhase{"policy_binding_prepare", api.ActivityLocalPhasePolicyBinding}
	PhasePolicyScopeResolve   = PrepPhase{"policy_scope_resolve", api.ActivityLocalPhasePolicyBinding}
	PhasePolicyIndexWait      = PrepPhase{"policy_index_wait", api.ActivityLocalPhasePolicyBinding}
	PhasePolicyIndexBuild     = PrepPhase{"policy_index_build", api.ActivityLocalPhasePolicyBinding}

	PhaseHistoryRead          = PrepPhase{"history_read", api.ActivityLocalPhaseHistoryRead}
	PhaseHistoryFit           = PrepPhase{"history_fit", api.ActivityLocalPhaseHistoryFit}
	PhaseHistoryFitRequest    = PrepPhase{"history_fit_request", api.ActivityLocalPhaseHistoryFit}
	PhaseHistoryBudgetMeasure = PrepPhase{"history_budget_measure", api.ActivityLocalPhaseHistoryFit}

	PhaseOutboundGate      = PrepPhase{"outbound_gate", api.ActivityLocalPhaseOutboundGate}
	PhaseDispatchAdmission = PrepPhase{"dispatch_admission", api.ActivityLocalPhaseOutboundGate}
	PhaseOutboundScreen    = PrepPhase{"outbound_screen", api.ActivityLocalPhaseOutboundGate}

	PhaseCredentialWait            = PrepPhase{"credential_wait", api.ActivityLocalPhaseCredentialWait}
	PhaseEvidenceWait              = PrepPhase{"evidence_wait", api.ActivityLocalPhaseCredentialWait}
	PhaseCredentialPublicationWait = PrepPhase{"credential_publication_wait", api.ActivityLocalPhaseCredentialWait}
	PhaseCredentialStep            = PrepPhase{"credential_step", api.ActivityLocalPhaseCredentialWait}
)

// PhaseOwner identifies the job a phase waits on when another call owns it.
// JoinedJob is the job whose work units count as this phase's progress.
type PhaseOwner struct {
	JobSeq    uint64
	CallID    string
	Role      CallRole
	JoinedJob string
}

func (o PhaseOwner) appendAttrs(dst []any) []any {
	if o.JobSeq != 0 {
		dst = append(dst, "owner_job_seq", o.JobSeq)
	}
	if o.CallID != "" {
		dst = append(dst, "owner_call_id", o.CallID)
	}
	if o.Role != "" {
		dst = append(dst, "owner_role", string(o.Role))
	}
	if o.JoinedJob != "" {
		dst = append(dst, "joined_job_id", o.JoinedJob)
	}
	return dst
}
