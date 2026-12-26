package verification

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs/observation"
	"github.com/lycaon/lycaon/internal/session/workercontext"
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

// evaluateCheckFreshness evaluates whether a bound verification check receipt is stale due to
// observed dependency changes across directories/roots, watcher overflow, or incomplete attribution.
func (o *ObservationBindings) evaluateCheckFreshness(
	ctx context.Context,
	sess *api.Session,
	root, checkID string,
) (observation.ReceiptFreshnessResult, bool) {
	if o == nil || o.workspaceTrackers == nil || sess == nil {
		return observation.ReceiptFreshnessResult{}, false
	}
	tracker, checkpointID := o.workspaceTrackers.TrackerForSession(workercontext.Job(ctx), sess.ID, root, sess.WorkspacePath)
	if tracker == nil {
		return observation.ReceiptFreshnessResult{}, false
	}
	o.obsMu.RLock()
	binding, ok := o.obsBindings[strings.TrimSpace(checkID)]
	o.obsMu.RUnlock()
	if !ok {
		binding, ok = o.workspaceTrackers.BindingForCheck(workercontext.Job(ctx), sess.ID, root, checkID)
	}
	if !ok {
		return observation.ReceiptFreshnessResult{}, false
	}
	return tracker.EvaluateReceiptFreshness(binding, checkpointID), true
}

func (o *ObservationBindings) checkStaleByObservation(ctx context.Context, sess *api.Session, root, checkID string) bool {
	res, ok := o.evaluateCheckFreshness(ctx, sess, root, checkID)
	return ok && res.Stale
}

func autoBindPassingRun(m *Service, ctx context.Context, sess *api.Session, checkID, revision string) {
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
	binding, ok := m.workspaceTrackers.BindVerificationReceipt(workercontext.Job(ctx), sess.ID, sess.WorkspacePath, root, checkID, ckpt, nil)
	if ok {
		m.RegisterCheckBinding(checkID, binding)
	}
}
