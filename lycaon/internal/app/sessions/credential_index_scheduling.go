package sessions

import (
	"context"

	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/repochange"
)

func (root *credentialRoot) makeStep(epoch repochange.Epoch, full bool, paths []string, pub <-chan struct{}, cov repochange.CredentialWatchCoverage, cause credentialStepCause, reason credentialProducerReason, earliest, opening uint64, qSize int, oldestMS int64, discardedPreCut int) credentialStep {
	root.trace.stepSeq++
	scope, count, maxDepth, rootInc := classifySelectedScope(full, paths, pub != nil)
	return credentialStep{
		epoch: epoch, full: full, paths: paths, publication: pub,
		inputEpoch: root.epoch, earliestEpoch: earliest, openingEpoch: opening,
		coverage: cov, coverageCause: cause, producerReason: reason,
		selectedScope: scope, scopeCount: count, scopeMaxDepth: maxDepth, rootIncluded: rootInc,
		queueSize: qSize, oldestAgeMS: oldestMS, discardedPreCut: discardedPreCut,
		jobSeq: root.trace.owner.jobSeq, stepNumber: root.trace.stepSeq,
		ownerCallID: root.trace.owner.callID, ownerRole: root.trace.owner.role,
	}
}

func (root *credentialRoot) makeCredentialStep(credEpoch repochange.Epoch, paths []string, pub <-chan struct{}, cov repochange.CredentialWatchCoverage, cause credentialStepCause, reason credentialProducerReason, earliest, opening uint64, qSize int, oldestMS int64, discardedPreCut int) credentialStep {
	root.trace.stepSeq++
	scope, count, maxDepth, rootInc := classifySelectedScope(false, paths, pub != nil)
	return credentialStep{
		credEpoch: credEpoch, credInputEpoch: root.credEpoch, isCredStream: true, triggerStream: "credential", paths: paths, publication: pub,
		inputEpoch: root.credEpoch, earliestEpoch: earliest, openingEpoch: opening,
		coverage: cov, coverageCause: cause, producerReason: reason,
		selectedScope: scope, scopeCount: count, scopeMaxDepth: maxDepth, rootIncluded: rootInc,
		queueSize: qSize, oldestAgeMS: oldestMS, discardedPreCut: discardedPreCut,
		jobSeq: root.trace.owner.jobSeq, stepNumber: root.trace.stepSeq,
		ownerCallID: root.trace.owner.callID, ownerRole: root.trace.owner.role,
	}
}

func (step credentialStep) streamName() string {
	if step.isCredStream {
		return "credential"
	}
	if step.full {
		return "both"
	}
	return "shared"
}

func (step credentialStep) triggerStreamName() string {
	if step.triggerStream != "" {
		return step.triggerStream
	}
	if step.isCredStream {
		return "credential"
	}
	return "shared"
}

func (step credentialStep) endEpoch() repochange.Epoch {
	if step.isCredStream {
		return step.credEpoch
	}
	return step.epoch
}

func (i *credentialIndex) awaitPublication(ctx context.Context, root *credentialRoot, step credentialStep) {
	pubStarted := i.now()
	_, pubSpan := observability.BeginBlockingPhase(ctx, observability.PhaseCredentialPublicationWait, observability.PhaseOwner{}, nil,
		"project_id", root.projectID, "root_id", root.id, "stream", step.streamName(),
		"job_seq", step.jobSeq, "step_number", step.stepNumber,
		"input_epoch", step.inputEpoch.Value, "producer_reason", string(step.producerReason),
	)
	var pubErr error
	select {
	case <-step.publication:
	case <-ctx.Done():
		pubErr = ctx.Err()
	}
	pubMS := max(int64(0), i.now().Sub(pubStarted).Milliseconds())
	pubSpan.End(pubErr, "publication_wait_ms", pubMS)
	rec := step.toRecord(root, nil, pubMS, pubErr, pubMS)
	rec.Phase = credentialPhasePublicationWait
	i.recordStep(ctx, rec)
}

// startBuildSpan opens the step's phase span. The step's attributes are
// emitted once, by its record when it settles.
func (i *credentialIndex) startBuildSpan(ctx context.Context, root *credentialRoot, step credentialStep, stats *credentialStepStats) (context.Context, *observability.PhaseSpan) {
	owner := observability.PhaseOwner{CallID: step.ownerCallID, Role: observability.CallRole(step.ownerRole)}
	return observability.BeginBlockingPhase(ctx, observability.PhaseCredentialStep, owner, func() []any {
		return []any{
			"enumerations", stats.enumerations.Load(), "directories", stats.directories.Load(),
			"credential_candidates", stats.candidates.Load(), "credential_bytes", stats.bytes.Load(),
		}
	}, "project_id", root.projectID, "root_id", root.id, "job_seq", step.jobSeq, "step_number", step.stepNumber)
}
