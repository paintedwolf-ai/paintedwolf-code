package verification

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs/observation"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// RegisterCheckBinding records an explicit VerificationBinding for checkID.
func (o *ObservationBindings) RegisterCheckBinding(checkID string, binding observation.VerificationBinding) {
	if o == nil || strings.TrimSpace(checkID) == "" {
		return
	}
	o.obsMu.Lock()
	defer o.obsMu.Unlock()
	if o.obsBindings == nil {
		o.obsBindings = make(map[string]observation.VerificationBinding)
	}
	o.obsBindings[strings.TrimSpace(checkID)] = binding
}

// EvaluateCheckFreshness evaluates whether a bound verification check receipt is stale due to
// observed dependency changes across directories/roots, watcher overflow, or incomplete attribution.
func (m *Service) EvaluateCheckFreshness(
	ctx context.Context,
	sess *api.Session,
	checkID string,
) (observation.ReceiptFreshnessResult, observation.VerificationBinding, bool) {
	if m == nil || sess == nil {
		return observation.ReceiptFreshnessResult{}, observation.VerificationBinding{}, false
	}
	root, err := m.sourceEvidenceRoot(ctx, sess)
	if err != nil {
		return observation.ReceiptFreshnessResult{}, observation.VerificationBinding{}, false
	}
	return m.evaluateCheckFreshness(ctx, sess, root, checkID)
}

// evaluateCheckFreshness evaluates whether a bound verification check receipt is stale due to
// observed dependency changes across directories/roots, watcher overflow, or incomplete attribution.
func (o *ObservationBindings) evaluateCheckFreshness(
	ctx context.Context,
	sess *api.Session,
	root, checkID string,
) (observation.ReceiptFreshnessResult, observation.VerificationBinding, bool) {
	if o == nil || o.workspaceTrackers == nil || sess == nil {
		return observation.ReceiptFreshnessResult{}, observation.VerificationBinding{}, false
	}
	tracker, checkpointID := o.workspaceTrackers.TrackerForSession(workercontext.Job(ctx), sess.ID, root, sess.WorkspacePath)
	if tracker == nil {
		return observation.ReceiptFreshnessResult{}, observation.VerificationBinding{}, false
	}
	o.obsMu.RLock()
	binding, ok := o.obsBindings[strings.TrimSpace(checkID)]
	o.obsMu.RUnlock()
	if !ok {
		binding, ok = o.workspaceTrackers.BindingForCheck(workercontext.Job(ctx), sess.ID, root, checkID)
	}
	if !ok {
		return observation.ReceiptFreshnessResult{}, observation.VerificationBinding{}, false
	}
	return tracker.EvaluateReceiptFreshness(binding, checkpointID), binding, true
}

func (o *ObservationBindings) checkStaleByObservation(ctx context.Context, sess *api.Session, root, checkID string) bool {
	res, _, ok := o.evaluateCheckFreshness(ctx, sess, root, checkID)
	return ok && res.Stale
}

type startBoundWorkspaceTrackers interface {
	BindVerificationReceiptAt(jobID, childSessionID, workspacePath, branchRoot, checkID, checkpointID string, scopeRoots []string, start observation.ScopeGenerationSnapshot) (observation.VerificationBinding, bool)
}

func autoBindPassingRun(m *Service, ctx context.Context, sess *api.Session, checkID, revision string, start tools.VerificationStartSnapshot) {
	checkID = strings.TrimSpace(checkID)
	if m == nil || m.workspaceTrackers == nil || sess == nil || checkID == "" {
		return
	}
	root, err := m.sourceEvidenceRoot(ctx, sess)
	if err != nil {
		return
	}
	tracker, ckpt := m.workspaceTrackers.TrackerForSession(workercontext.Job(ctx), sess.ID, root, sess.WorkspacePath)
	if tracker == nil {
		return
	}
	if ckpt == "" {
		ckpt = strings.TrimSpace(revision)
	}
	// Both readers must assess the same snapshot even if a change arrives
	// while the terminal result is being recorded.
	var binding observation.VerificationBinding
	var ok bool
	if binder, hasAt := m.workspaceTrackers.(startBoundWorkspaceTrackers); hasAt && start.ScopeSourceGeneration > 0 {
		obsStart := observation.ScopeGenerationSnapshot{
			ScopeSourceGeneration: start.ScopeSourceGeneration,
			RootSourceGenerations: start.RootSourceGenerations,
		}
		if len(start.RootWatchEpochs) > 0 {
			obsStart.RootWatchEpochs = make(map[string]observation.WatchEpoch, len(start.RootWatchEpochs))
			for rID, ep := range start.RootWatchEpochs {
				obsStart.RootWatchEpochs[rID] = observation.WatchEpoch{BootID: ep.BootID, Value: ep.Value}
			}
		}
		binding, ok = binder.BindVerificationReceiptAt(workercontext.Job(ctx), sess.ID, sess.WorkspacePath, root, checkID, ckpt, nil, obsStart)
	} else {
		binding, ok = m.workspaceTrackers.BindVerificationReceipt(workercontext.Job(ctx), sess.ID, sess.WorkspacePath, root, checkID, ckpt, nil)
	}
	if ok {
		m.RegisterCheckBinding(checkID, binding)
	}
}
