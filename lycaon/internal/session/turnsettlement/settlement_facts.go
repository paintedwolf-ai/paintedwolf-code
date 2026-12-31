package turnsettlement

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/promptresult"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
)

func (m *Service) buildTurnSettlementFacts(
	hostCtx, turnCtx context.Context,
	sessionID string,
	hostTurn bool,
	closeoutID string,
	eligibility *promptresult.EligibilityDisposition,
) loopwake.TurnSettlementFacts {
	facts := m.progressFacts(hostCtx, sessionID)
	facts.Origin = loopwake.TurnOriginUser
	if hostTurn {
		facts.Origin = loopwake.TurnOriginHost
	}
	facts.TurnID = actionoutcome.CurrentTurn(turnCtx).ID()
	blockedReport := closeoutID != "" && eligibility.AllowsBlockedReport()
	if blockedReport && facts.HasProgressVersion &&
		((eligibility.PendingProgressCount > 0 && !facts.OpenRequiredProgress) || facts.ProgressVersion != eligibility.ProgressVersion || facts.RunID != eligibility.RunID) {
		// A superseded report cannot carry its pending rows into a new decision.
		return facts
	}
	facts.CloseoutID = closeoutID
	if eligibility == nil {
		return facts
	}
	settled := eligibility.AllowsOrdinaryCompletion()
	facts.SideReply = eligibility.IsSideReply()
	facts.ReportedBlocker = blockedReport
	if blockedReport && !facts.HasProgressVersion && facts.ProgressUnread == nil {
		facts.ProgressUnread = &workeroutcomes.ReadUnknownError{
			Kind: workeroutcomes.ReadUnknownMissingDependencies, SessionID: sessionID, Detail: "progress reader not configured",
		}
	}
	facts.HasLiveDependency = eligibility.HasLiveDependency()
	facts.OpenRequiredProgress = facts.OpenRequiredProgress || eligibility.PendingProgressCount > 0
	if eligibility.RunID != "" {
		facts.RunID = eligibility.RunID
	}
	facts.IntentID = eligibility.IntentID
	if eligibility.Status == promptresult.EligibilityStatusUnknown &&
		eligibility.BlockReason == string(workeroutcomes.EligibilityBlockUnknownProgressRead) {
		facts.ProgressUnread = errors.Join(facts.ProgressUnread, eligibility.Unread)
	}
	if eligibility.Status != promptresult.EligibilityStatusUnspecified {
		facts.ObservedWorkerGeneration = eligibility.WorkerGeneration
		facts.HasObservedWorkerGeneration = true
		if settled && facts.HasProgressVersion && eligibility.ProgressVersion != facts.ProgressVersion {
			facts.ProgressVersion = eligibility.ProgressVersion
			settled = false
		}
	}
	facts.OrdinarySettled = &settled
	return facts
}

func (m *Service) progressFacts(ctx context.Context, sessionID string) loopwake.TurnSettlementFacts {
	if m == nil || m.progress == nil {
		return loopwake.TurnSettlementFacts{}
	}
	rootID := sessionID
	if m.store != nil {
		var err error
		rootID, err = sessiontree.RootOf(ctx, m.store, sessionID)
		if err != nil {
			return loopwake.TurnSettlementFacts{ProgressReadUnknown: true}
		}
	}
	snap, err := m.progress.Snapshot(ctx, rootID)
	if err != nil {
		return loopwake.TurnSettlementFacts{ProgressUnread: err}
	}
	version, err := snap.StoredVersion()
	if err != nil {
		return loopwake.TurnSettlementFacts{ProgressUnread: err, ProgressSessionID: rootID}
	}
	return loopwake.TurnSettlementFacts{
		RunID:                snap.RunID,
		ProgressSessionID:    rootID,
		ProgressVersion:      version,
		HasProgressVersion:   true,
		OpenRequiredProgress: snap.HasOpenSteps(),
	}
}
