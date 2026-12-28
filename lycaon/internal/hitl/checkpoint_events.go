package hitl

import (
	"context"
	"database/sql"
	"strings"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/pkg/api"
)

// EventsViaOutbox reports whether committed mutations own event delivery.
func (s *SQLStore) EventsViaOutbox() bool { return s.outbox != nil }

// Worker registration and checkpoint changes share commit order. A child
// approval must never arrive before the worker that gives it a parent view.
func (s *SQLStore) enqueueCheckpointTx(ctx context.Context, tx *sql.Tx, row StoredCheckpoint) error {
	if s.outbox == nil {
		return nil
	}
	return s.outbox.EnqueueTx(ctx, tx, api.EventTopicCheckpoint,
		events.PublishKey{Project: row.ProjectID, Session: row.SessionID}, StoredCheckpointToEvent(row))
}

type EventPublisher interface {
	PublishCheckpoint(ctx context.Context, projectIDOrDir, sessionID string, ev api.CheckpointEvent)
	PublishAttention(ctx context.Context)
}

// announceResolved skips events staged by the outbox and always refreshes attention.
func (m *Checkpoints) announceResolved(ctx context.Context, row StoredCheckpoint, viaOutbox bool) {
	m.socketOwners.release(row.ID)
	if !viaOutbox {
		m.publishEvent(ctx, row)
		return
	}
	if m.events != nil {
		m.events.PublishAttention(ctx)
	}
}

func (m *Checkpoints) publishEvent(ctx context.Context, row StoredCheckpoint) {
	if m.events == nil || m.Store.EventsViaOutbox() {
		return
	}
	m.events.PublishCheckpoint(ctx, row.ProjectID, row.SessionID, StoredCheckpointToEvent(row))
}

func checkpointDecisionMeta(row StoredCheckpoint, status api.CheckpointStatus) api.CheckpointDecisionMeta {
	decision := api.CheckpointDecisionMeta{
		CheckpointID:   row.ID,
		Kind:           row.Kind,
		Status:         status,
		Tool:           decisionTool(row),
		Subject:        decisionSubject(row),
		CausingCommand: decisionCausingCommand(row),
		Location:       decisionLocation(row),
	}
	if status == api.CheckpointStatusRejected {
		decision.Guidance = rejectionGuidance(row)
	}
	if row.Result != nil && len(row.Result.GrantIDs) > 0 {
		decision.GrantIDs = append([]string(nil), row.Result.GrantIDs...)
		decision.GrantScope = api.ApprovalGrantScope(row.Result.GrantScope)
		decision.GrantTitle = strings.TrimSpace(row.Result.GrantTitle)
	}
	return decision
}

// rejectionGuidance reads the human direction each checkpoint kind records.
func rejectionGuidance(row StoredCheckpoint) string {
	switch row.Kind {
	case api.CheckpointKindToolApproval:
		if row.Result != nil {
			return strings.TrimSpace(row.Result.Comments)
		}
	case api.CheckpointKindContentApply:
		if row.ContentResult != nil {
			return strings.TrimSpace(row.ContentResult.Guidance)
		}
	}
	return ""
}

// checkpointToolCallID reads the gated call from the one place each checkpoint
// kind records it.
func checkpointToolCallID(row StoredCheckpoint) string {
	switch row.Kind {
	case api.CheckpointKindToolApproval:
		return stringField(row.Payload, "tool_call_id")
	case api.CheckpointKindContentApply:
		if apply := contentApplyFromPayload(row); apply != nil {
			return strings.TrimSpace(apply.ToolCallID)
		}
	}
	return ""
}

func approvalRecordInput(row StoredCheckpoint, status api.CheckpointStatus) authzledger.ApprovalDecisionRecord {
	action := proposedActionFromCheckpoint(row)
	rec := authzledger.ApprovalDecisionRecord{
		ToolCallID:       checkpointToolCallID(row),
		SessionID:        row.SessionID,
		CheckpointID:     row.ID,
		Tool:             action.Invocation.Tool,
		Args:             action.Invocation.Args,
		Files:            action.Invocation.Files,
		ProjectDir:       action.Scope.ProjectDir,
		ResolvedBy:       resolutionBy(row.Resolution),
		ResolverPersonID: resolutionPersonID(row.Resolution),
		ResolverPolicy:   resolutionPolicy(row.Resolution),
		GrantScope:       authzledger.GrantScopeOnce,
	}
	if raw, ok := row.Payload["approval_plan"].(map[string]any); ok {
		if plan, err := approvalPlanFromMap(raw); err == nil {
			rec.PlanID = plan.ID
			rec.ActionDigest = plan.ActionDigest
			rec.SubjectKind = string(plan.Subject.Kind)
			rec.SubjectTitle = plan.Subject.Title
			rec.Gate = string(plan.Presentation.Gate)
			for _, reason := range plan.Reasons {
				rec.Reasons = append(rec.Reasons, string(reason))
			}
			for _, rule := range plan.Presentation.ApprovalRules {
				rec.ApprovalRules = append(rec.ApprovalRules, authzledger.ApprovalRuleCitation{
					Category: rule.Category, Pattern: rule.Pattern, Effect: rule.Effect,
					UnitID: rule.UnitID, PackID: rule.PackID, Scope: rule.Scope,
				})
			}
		}
	}
	if row.Result != nil {
		rec.SelectedOptionID = row.Result.OptionID
		rec.GrantIDs = append([]string(nil), row.Result.GrantIDs...)
		switch row.Result.GrantScope {
		case ApprovalGrantScopeOnce:
			rec.GrantScope = authzledger.GrantScopeOnce
		case ApprovalGrantScopeChat:
			rec.GrantScope = authzledger.GrantScopeSession
		case ApprovalGrantScopeProject, ApprovalGrantScopeDevice:
			rec.GrantScope = authzledger.GrantScopePersistent
		}
	}
	switch status {
	case api.CheckpointStatusApproved:
		rec.Outcome = authzledger.OutcomeAllowed
	case api.CheckpointStatusExpired:
		rec.Outcome = authzledger.OutcomeDenied
		rec.RejectCode = policycode.ApprovalExpired.String()
	case api.CheckpointStatusCanceled:
		rec.Outcome = authzledger.OutcomeDenied
		rec.RejectCode = policycode.ApprovalCanceled.String()
	case api.CheckpointStatusPending, api.CheckpointStatusRejected:
		rec.Outcome = authzledger.OutcomeDenied
		rec.RejectCode = policycode.ApprovalDenied.String()
	default:
		rec.Outcome = authzledger.OutcomeDenied
		rec.RejectCode = policycode.ApprovalDenied.String()
	}
	return rec
}

func proposedActionFromCheckpoint(row StoredCheckpoint) ProposedAction {
	return ProposedAction{
		Invocation: ActionInvocation{
			Tool:  row.ToolName,
			Args:  cloneArgs(row.Args),
			Files: append([]string(nil), row.Files...),
		},
		Scope: ActionScope{
			ProjectID:  row.ProjectID,
			ProjectDir: row.ProjectDir,
			SessionID:  row.SessionID,
		},
	}
}

// Ensure Manager implements CheckpointManager.
var _ CheckpointManager = (*Checkpoints)(nil)
