package workeradmission

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/session/workflowfacts"
	"github.com/lycaon/lycaon/pkg/api"
)

// WorkerCycleGuardDeps wires in-flight worker checks for coordinator task().
type WorkerCycleGuardDeps struct {
	Workers         workeroutcomes.CycleLedger
	MaxWorkers      func(ctx context.Context, sessionID string) int
	MaxReadWorkers  func(ctx context.Context, sessionID string) int
	MaxWriteWorkers func(ctx context.Context, sessionID string) int
	// PendingObligations names the phase work that has to settle before dispatch.
	PendingObligations func(ctx context.Context, sessionID string) (workflowfacts.PendingObligations, error)
	// RepoKnownEmpty reports whether the session workspace is empty.
	RepoKnownEmpty func(ctx context.Context, workspacePath string) bool
	// Starting are the workers that the same request starts before this one. One
	// that waits for another worker takes no slot.
	Starting []api.WorkerTask
}

// ObserveTaskDispatch publishes the requested worker's guard facts for any
// session that calls task, so the policy never judges the caller's own profile.
func ObserveTaskDispatch(
	ctx context.Context,
	deps WorkerCycleGuardDeps,
	sess *api.Session,
	identity TaskIdentity,
	gc *oar.GuardContext,
) error {
	if gc == nil || sess == nil || gc.Invocation.Tool != "task" {
		return nil
	}
	if deps.PendingObligations != nil && surface.IsCoordinatorParent(sess) {
		state, err := deps.PendingObligations(ctx, sess.ID)
		if err != nil {
			return err
		}
		if len(state.Kinds) > 0 {
			gc.Session.Phase = state.Phase
			gc.Workflow.PhaseObligationPending = true
			gc.Workflow.PhaseObligationKinds = strings.Join(state.Kinds, ", ")
			gc.PutRejectData(policycode.WorkflowObligationPending.String(), map[string]any{
				"phase":                  state.Phase,
				"phase_obligation_kinds": gc.Workflow.PhaseObligationKinds,
			})
			return nil
		}
	}
	agentType, scope := identity.AgentType, identity.Scope
	caps := parallelTaskCaps(ctx, deps, sess)
	publishTaskScopeFacts(gc, scope, caps, agentType)
	gc.Workers.ProfileMutationCapable = identity.MutationCapable
	publishRepoEmptyReadOnlyFacts(ctx, deps, sess, agentType, gc)
	if code := ValidateTaskScopeForProfile(identity.MutationCapable, true, scope); code != "" {
		observeCoordinatorTaskScope(gc, code, scope, nil, caps, agentType, "")
		return nil
	}
	if gc.Grounding.RepoKnownEmpty && !gc.Workers.ProfileMutationCapable && gc.Grounding.ProfileSurveysProjectTree {
		observeCoordinatorTaskScope(gc, policycode.RepoEmptyReadOnlyWorker.String(), scope, nil, caps, agentType, "")
		return nil
	}
	if rejection, vErr := ValidateStackedBase(ctx, deps.Workers, sess.ID, sess.WorkspacePath, scope); vErr != nil {
		return vErr
	} else if rejection.Code != "" {
		data := map[string]any{
			"scope_mode":  string(scope.Normalized().Mode),
			"scope_paths": scope.Normalized().Paths,
		}
		if agentType != "" {
			data["agent_type"] = agentType
		}
		for k, v := range rejection.Data {
			data[k] = v
		}
		publishOverlayBaseFacts(gc, scope, rejection.Code)
		gc.PutRejectData(rejection.Code, data)
		return nil
	}
	publishOverlayBaseFacts(gc, scope, "")
	reading, err := workeroutcomes.ReadParent(ctx, workeroutcomes.ReadParentRequest{
		ProjectID:            sess.ProjectID,
		CoordinatorSessionID: sess.ID,
		Ledger:               deps.Workers,
	})
	if err != nil {
		return err
	}
	capacity := reading.Capacity()
	for _, task := range deps.Starting {
		if len(task.AfterWorkers) > 0 {
			continue
		}
		capacity.OccupiedSlots++
		if task.EffectiveScope().IsWrite() {
			capacity.OccupiedWriteSlots++
		} else {
			capacity.OccupiedReadSlots++
		}
		capacity.OccupiedJobs = append(capacity.OccupiedJobs, task)
	}
	active := capacity.OccupiedJobs
	gc.Workers.ActiveWorkerCount = int64(capacity.OccupiedSlots)
	gc.Workers.WorkersIdle = reading.WholeSetWait("").Satisfied
	gc.Workers.ActiveReadCount, gc.Workers.ActiveWriteCount = int64(capacity.OccupiedReadSlots), int64(capacity.OccupiedWriteSlots)
	gc.Workers.WorkerSpawnBlocked = capacity.OccupiedSlots >= caps.MaxTotal || TaskScopeCapExceeded(active, scope, caps)
	if !gc.Workers.WorkerSpawnBlocked {
		return nil
	}
	observeCoordinatorTaskScope(gc, policycode.CoordinatorWorkerInFlight.String(), scope, active, caps, agentType, "")
	return nil
}

func publishRepoEmptyReadOnlyFacts(
	ctx context.Context,
	deps WorkerCycleGuardDeps,
	sess *api.Session,
	agentType string,
	gc *oar.GuardContext,
) {
	if surveys, ok := prompts.AgentSurveysProjectTree(agentType); ok {
		gc.Grounding.ProfileSurveysProjectTree = surveys
	}
	if deps.RepoKnownEmpty == nil || sess == nil {
		return
	}
	gc.Grounding.RepoKnownEmpty = deps.RepoKnownEmpty(ctx, strings.TrimSpace(sess.WorkspacePath))
}

func publishTaskScopeFacts(gc *oar.GuardContext, scope api.TaskScope, caps ParallelTaskCaps, agentType string) {
	n := scope.Normalized()
	gc.Workers.ScopeMode = string(n.Mode)
	if gc.ObservationData == nil {
		gc.ObservationData = map[string]any{}
	}
	gc.ObservationData["agent_type"] = agentType
	gc.Workers.MaxWorkers = int64(caps.MaxTotal)
	gc.Workers.MaxReadWorkers = int64(caps.MaxRead)
	gc.Workers.MaxWriteWorkers = int64(caps.MaxWrite)
	gc.Workers.BaseOverlayID = strings.TrimSpace(n.BaseOverlayID)
}

func publishOverlayBaseFacts(gc *oar.GuardContext, scope api.TaskScope, code string) {
	gc.Workers.BaseOverlayChecked = true
	gc.Workers.BaseOverlayID = strings.TrimSpace(scope.Normalized().BaseOverlayID)
	switch code {
	case "":
		gc.Workers.BaseOverlayResolves = gc.Workers.BaseOverlayID != ""
		gc.Workers.BaseOverlayPending = gc.Workers.BaseOverlayID != ""
	case policycode.OverlayBaseMissing.String():
		gc.Workers.BaseOverlayResolves = false
		gc.Workers.BaseOverlayPending = false
	case policycode.OverlayBaseNotPending.String():
		gc.Workers.BaseOverlayResolves = true
		gc.Workers.BaseOverlayPending = false
	}
}

// observeCoordinatorTaskScope publishes one task rejection.
func observeCoordinatorTaskScope(
	gc *oar.GuardContext,
	code string,
	scope api.TaskScope,
	active []api.WorkerTask,
	caps ParallelTaskCaps,
	agentType string,
	reason string,
) {
	publishTaskScopeFacts(gc, scope, caps, agentType)
	data := map[string]any{
		"scope_mode":  string(scope.Normalized().Mode),
		"scope_paths": scope.Normalized().Paths,
	}
	if agentType != "" {
		data["agent_type"] = agentType
	}
	if active != nil {
		gc.Workers.ActiveWorkerCount = int64(len(active))
		// Keep the released occurrence field alongside the typed stock binding.
		data["active_count"] = len(active)
		data["active_worker_count"] = gc.Workers.ActiveWorkerCount
		gc.Workers.WorkersIdle = len(active) == 0
	}
	if code == policycode.CoordinatorWorkerInFlight.String() {
		data["max_workers"] = caps.MaxTotal
		data["active_read_count"] = gc.Workers.ActiveReadCount
		data["active_write_count"] = gc.Workers.ActiveWriteCount
		data["max_read_workers"] = caps.MaxRead
		data["max_write_workers"] = caps.MaxWrite
	}
	if reason = strings.TrimSpace(reason); reason != "" {
		data["reason"] = reason
	}
	gc.PutRejectData(code, data)
}

func parallelTaskCaps(ctx context.Context, deps WorkerCycleGuardDeps, sess *api.Session) ParallelTaskCaps {
	maxTotal := 0
	maxRead := 0
	maxWrite := 0
	if deps.MaxWorkers != nil && sess != nil {
		maxTotal = deps.MaxWorkers(ctx, sess.ID)
	}
	if deps.MaxReadWorkers != nil && sess != nil {
		maxRead = deps.MaxReadWorkers(ctx, sess.ID)
	}
	if deps.MaxWriteWorkers != nil && sess != nil {
		maxWrite = deps.MaxWriteWorkers(ctx, sess.ID)
	}
	return ResolveParallelTaskCaps(maxTotal, maxRead, maxWrite)
}
