package session

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/runeclamp"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

// sandboxAskCommandSummaryRunes bounds the command line echoed onto an approval
// card: long enough to recognize the call, short enough not to become the card.
const sandboxAskCommandSummaryRunes = 160

// sandboxAskCommandSummary is the command line as an approval card shows it.
func sandboxAskCommandSummary(command string) string {
	return runeclamp.Clamp(strings.TrimSpace(command), sandboxAskCommandSummaryRunes)
}

// sandboxAskCard is a checkpoint request assembled after admission.
type sandboxAskCard struct {
	Action   hitl.ProposedAction
	Title    string
	Plan     *hitl.ApprovalPlan
	Decision *gate.Decision
	// ApprovalMatches are saved-approval rules already covering this action.
	ApprovalMatches []hitl.ApprovalRuleMatch
}

// sandboxAskRequest is one ask in the vocabulary the lifecycle needs.
type sandboxAskRequest struct {
	Gate        approvalstate.AskGate
	Checkpoints hitl.CheckpointManager
	Authz       authzledger.Recorder

	InvokingSessionID string
	// Key is the typed capability ask key (kind and canonical subject).
	Key           approvalstate.AskKey
	ReviewKeys    []string
	ToolCallID    string
	ReservationID string
	ProjectID     string
	// Tool and AskFamily attribute a suppressed ask in the authz ledger.
	Tool      string
	AskFamily string
	// CheckpointLabel prefixes the error when RequestCheckpoint fails.
	CheckpointLabel string
	// AlreadyAuthorized re-checks under LockPublish whether a reusable grant now covers the ask.
	AlreadyAuthorized func() bool

	BuildCard func() (sandboxAskCard, error)
}

// sandboxAskAuthorizationSource distinguishes a card answer from an existing
// permission found under LockPublish before a card is created.
type sandboxAskAuthorizationSource uint8

const (
	sandboxAskAuthNone sandboxAskAuthorizationSource = iota
	sandboxAskAuthCard
	sandboxAskAuthExistingGrant
)

// sandboxAskResolution is the capability-neutral answer to one ask.
type sandboxAskResolution struct {
	OptionID string
	// Answered reports whether the request reached a terminal answer.
	Answered            bool
	Raised              bool
	Authorized          bool
	AuthorizationSource sandboxAskAuthorizationSource
	Denied              bool
	HumanDeclined       bool
	DenialCause         isolation.PathDenialCause
	// ResolvedBy names who ended a rejection no person decided.
	ResolvedBy   string
	UserGuidance string
}

// secretApprovedByCard reports whether a card displaying permission was approved.
// An existing capability grant never approves a secret permission.
func (r sandboxAskResolution) secretApprovedByCard(permission *hitl.SecretPermission) bool {
	return r.Authorized && r.AuthorizationSource == sandboxAskAuthCard && permission != nil
}

// awaitSandboxAsk runs one ask from guard to settled checkpoint.
func awaitSandboxAsk(ctx context.Context, req sandboxAskRequest) (sandboxAskResolution, error) {
	var out sandboxAskResolution
	if req.Gate == nil || req.Checkpoints == nil || req.BuildCard == nil {
		return out, nil
	}
	if req.AlreadyAuthorized == nil {
		return out, fmt.Errorf("%s ask missing AlreadyAuthorized check", req.CheckpointLabel)
	}
	if !req.Key.Valid() {
		return out, approvalstate.ErrInvalidAskKey
	}
	if hitl.HasPreparedApprovalAnswers(ctx) {
		card, err := req.BuildCard()
		if err != nil {
			return out, err
		}
		if final, ok := hitl.PreparedApprovalAnswer(ctx, &card.Action, card.Plan); ok {
			if card.Plan.Subject.Kind == hitl.ApprovalSubjectPathAccess && !preparedAnswerIsCurrentAction(final) {
				return out, &toolrejection.ToolReject{Code: policycode.SandboxApprovalUnavailable, Data: map[string]any{"reason": "approval did not install authority"}}
			}
			return sandboxAskAnswer(final), nil
		}
		return out, &toolrejection.ToolReject{Code: policycode.SandboxApprovalUnavailable, Data: map[string]any{"reason": "reviewed capabilities changed before execution"}}
	}

	card, err := req.BuildCard()
	if err != nil {
		return out, err
	}
	checkpoint := req.checkpoint(card)
	if res, suppressed, err := checkSandboxAskSuppressed(ctx, req, checkpoint); err != nil || suppressed {
		return res, err
	}
	reservationID := req.ReservationID
	if reservationID == "" {
		reservationID = req.ToolCallID
	}
	// Cards that do not share across invocations (either by key kind or because
	// they offer a single-use "Allow once" rung) are never registered as shared
	// pending checkpoints. Shareable keys still join an already-pending review,
	// and all keys preserve duplicate-tool-call guards and publish serialization.
	if !req.Key.SharesCard() || planOffersSingleUse(card.Plan) {
		unlock, err := req.Gate.LockPublish(req.InvokingSessionID, req.Key)
		if err != nil {
			return out, err
		}
		begin, existing := beginSandboxAsk(ctx, req.Gate, req.Checkpoints, req.InvokingSessionID, req.Key, reservationID)
		if begin == approvalstate.SandboxAskMint {
			if res, decided, err := recheckSandboxAskDecided(ctx, req, checkpoint); err != nil || decided {
				req.Gate.AbortMint(req.InvokingSessionID, reservationID)
				unlock()
				return res, err
			}
		}
		unlock()
		switch begin {
		case approvalstate.SandboxAskInvalidKey:
			return out, approvalstate.ErrInvalidAskKey
		case approvalstate.SandboxAskSkipToolCall:
			recordSandboxAskSuppressed(ctx, req, authzledger.AskSuppressedCauseDuplicateToolCall)
			return out, nil
		case approvalstate.SandboxAskNoChat:
			return out, approvalstate.ErrNoChatSession
		case approvalstate.SandboxAskJoin:
			return settleSandboxAsk(ctx, req.Checkpoints, existing)
		case approvalstate.SandboxAskMint:
		default:
			return out, nil
		}
		if err := hitl.PrepareApproval(ctx, checkpoint); err != nil {
			req.Gate.AbortMint(req.InvokingSessionID, reservationID)
			return out, err
		}
		resp, err := req.Checkpoints.RequestCheckpoint(ctx, checkpoint)
		if err != nil {
			req.Gate.AbortMint(req.InvokingSessionID, reservationID)
			return out, fmt.Errorf("%s checkpoint: %w", req.CheckpointLabel, err)
		}
		return settleSandboxAsk(ctx, req.Checkpoints, resp.CheckpointID)
	}

	unlock, err := req.Gate.LockPublish(req.InvokingSessionID, req.Key)
	if err != nil {
		return out, err
	}
	begin, existing := beginSandboxAsk(ctx, req.Gate, req.Checkpoints, req.InvokingSessionID, req.Key, reservationID)
	switch begin {
	case approvalstate.SandboxAskInvalidKey:
		unlock()
		return out, approvalstate.ErrInvalidAskKey
	case approvalstate.SandboxAskSkipToolCall:
		unlock()
		recordSandboxAskSuppressed(ctx, req, authzledger.AskSuppressedCauseDuplicateToolCall)
		return out, nil
	case approvalstate.SandboxAskJoin:
		unlock()
		return settleSandboxAsk(ctx, req.Checkpoints, existing)
	case approvalstate.SandboxAskNoChat:
		unlock()
		return out, approvalstate.ErrNoChatSession
	case approvalstate.SandboxAskMint:
	}
	if res, decided, err := recheckSandboxAskDecided(ctx, req, checkpoint); err != nil || decided {
		req.Gate.AbortMint(req.InvokingSessionID, reservationID)
		unlock()
		return res, err
	}

	if err := hitl.PrepareApproval(ctx, checkpoint); err != nil {
		req.Gate.AbortMint(req.InvokingSessionID, reservationID)
		unlock()
		return out, err
	}
	resp, err := req.Checkpoints.RequestCheckpoint(ctx, checkpoint)
	if err != nil {
		req.Gate.AbortMint(req.InvokingSessionID, reservationID)
		unlock()
		return out, fmt.Errorf("%s checkpoint: %w", req.CheckpointLabel, err)
	}
	req.Gate.RegisterPending(req.InvokingSessionID, req.Key, resp.CheckpointID)
	unlock()
	return settleSandboxAsk(ctx, req.Checkpoints, resp.CheckpointID)
}

func checkSandboxAskSuppressed(ctx context.Context, req sandboxAskRequest, checkpoint hitl.CheckpointRequest) (sandboxAskResolution, bool, error) {
	for _, key := range checkpoint.ReviewKeys {
		suppressed, err := req.Checkpoints.ApprovalReviewSuppressed(ctx, req.InvokingSessionID, key)
		if err != nil {
			return sandboxAskResolution{}, false, err
		}
		if suppressed {
			recordSandboxAskSuppressed(ctx, req, authzledger.AskSuppressedCausePriorDeny)
			return sandboxAskResolution{
				Answered: true, Raised: true, Denied: true,
				DenialCause: isolation.PathDenialPriorUserDeclined,
			}, true, nil
		}
	}
	return sandboxAskResolution{}, false, nil
}

func recheckSandboxAskDecided(ctx context.Context, req sandboxAskRequest, checkpoint hitl.CheckpointRequest) (sandboxAskResolution, bool, error) {
	if req.AlreadyAuthorized != nil && req.AlreadyAuthorized() {
		return sandboxAskResolution{
			Answered:            true,
			Authorized:          true,
			AuthorizationSource: sandboxAskAuthExistingGrant,
		}, true, nil
	}
	return checkSandboxAskSuppressed(ctx, req, checkpoint)
}

func (req sandboxAskRequest) checkpoint(card sandboxAskCard) hitl.CheckpointRequest {
	keys := hitl.ApprovalReviewKeys(hitl.CheckpointRequest{ReviewKeys: append(req.ReviewKeys, req.Key.ReviewKey(req.AskFamily))})
	return hitl.CheckpointRequest{
		SessionID: req.InvokingSessionID, Kind: api.CheckpointKindToolApproval, Title: card.Title,
		ToolCallID: req.ToolCallID, ProjectID: req.ProjectID, Type: hitl.DecisionTypeApprove,
		ProposedAction: &card.Action, ApprovalPlan: card.Plan, Decision: card.Decision,
		ApprovalMatches: card.ApprovalMatches, ReviewKeys: keys,
	}
}

// planOffersSingleUse reports whether plan offers an "Allow once" option scoped
// to a single invocation. Such cards must never be shared across invocations.
func preparedAnswerIsCurrentAction(final *hitl.CheckpointResponse) bool {
	if final == nil || final.Result == nil {
		return false
	}
	switch strings.TrimSpace(final.Result.OptionID) {
	case "path_access_once", "capabilities_once", "approve_once":
		return true
	}
	return false
}

func planOffersSingleUse(plan *hitl.ApprovalPlan) bool {
	if plan == nil {
		return false
	}
	for _, opt := range plan.Options {
		if opt.Rung == hitl.ApprovalRungOnce && !opt.Disabled {
			return true
		}
	}
	return false
}

// beginSandboxAsk reserves a new ask or joins a still-pending checkpoint.
// A stored registration is cleared only when the checkpoint's stored state
// confirms it has ended.
func beginSandboxAsk(ctx context.Context, gate approvalstate.AskGate, checkpoints hitl.CheckpointManager, invokingSessionID string, key approvalstate.AskKey, reservationID string) (approvalstate.SandboxAskBegin, string) {
	begin, existing := gate.Begin(invokingSessionID, key, reservationID)
	if begin == approvalstate.SandboxAskJoin && checkpointTerminal(ctx, checkpoints, existing) {
		gate.FinishCheckpoint(invokingSessionID, key, existing)
		begin, existing = gate.Begin(invokingSessionID, key, reservationID)
	}
	return begin, existing
}

// checkpointTerminal reports whether checkpointID is confirmed non-pending.
// A missing checkpoint has ended; transient lookup errors return false so live
// ownership is preserved.
func checkpointTerminal(ctx context.Context, checkpoints hitl.CheckpointManager, checkpointID string) bool {
	if checkpoints == nil || strings.TrimSpace(checkpointID) == "" {
		return true
	}
	resp, err := checkpoints.PollCheckpoint(ctx, checkpointID)
	if err != nil {
		return errors.Is(err, hitl.ErrCheckpointNotFound)
	}
	return resp == nil || resp.Status != api.CheckpointStatusPending
}

// settleSandboxAsk waits for checkpointID to reach an answer. A waiter that
// leaves never clears the gate registration; beginSandboxAsk clears an ended
// registration once the store confirms the checkpoint is no longer pending.
func settleSandboxAsk(ctx context.Context, checkpoints hitl.CheckpointManager, checkpointID string) (sandboxAskResolution, error) {
	final, err := hitl.WaitForCheckpoint(ctx, checkpoints, checkpointID)
	if err != nil {
		return sandboxAskResolution{}, err
	}
	return sandboxAskAnswer(final), nil
}

func sandboxAskAnswer(final *hitl.CheckpointResponse) sandboxAskResolution {
	authorized := hitl.CheckpointAuthorizes(final)
	rejected := final != nil && final.Status == api.CheckpointStatusRejected
	humanDeclined := rejected && final.ResolvedBy == authzledger.ResolvedByHuman
	cause, resolvedBy := isolation.PathDenialNone, ""
	switch {
	case humanDeclined:
		cause = isolation.PathDenialUserDeclined
	case rejected:
		cause, resolvedBy = isolation.PathDenialNonHumanRejected, final.ResolvedBy
	}
	guidance := ""
	if humanDeclined {
		guidance = resolvedUserGuidance(final)
	}
	option := ""
	authSource := sandboxAskAuthNone
	if authorized {
		option = final.Result.OptionID
		authSource = sandboxAskAuthCard
	}
	return sandboxAskResolution{
		OptionID:            option,
		Answered:            true,
		Raised:              true,
		Authorized:          authorized,
		AuthorizationSource: authSource,
		Denied:              rejected,
		HumanDeclined:       humanDeclined,
		DenialCause:         cause,
		ResolvedBy:          resolvedBy,
		UserGuidance:        guidance,
	}
}

func recordSandboxAskSuppressed(ctx context.Context, req sandboxAskRequest, cause string) {
	if req.Authz == nil {
		return
	}
	_ = req.Authz.AppendCapabilityRecord(ctx, authzledger.CapabilityRecord{
		SessionID: req.InvokingSessionID, Action: authzledger.ActionAskSuppressed,
		Outcome: authzledger.OutcomeDenied, ResolvedBy: authzledger.ResolvedBySystemDeny,
		Tool: req.Tool, SuppressionCause: cause,
		AskFamily: req.AskFamily, FailClosed: false,
	})
}

// askSessionIDs returns the invoking session and its chat.
func askSessionIDs(ctx context.Context, store sessiontree.Reader, sessionID, parentSessionID string) (string, string) {
	invokingSessionID := strings.TrimSpace(sessionID)
	if invokingSessionID == "" {
		invokingSessionID = strings.TrimSpace(parentSessionID)
	}
	if invokingSessionID == "" {
		return "", ""
	}
	rootSessionID := sessiontree.RootID(ctx, store, invokingSessionID)
	if rootSessionID == "" {
		rootSessionID = invokingSessionID
	}
	return invokingSessionID, rootSessionID
}
