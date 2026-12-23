package hitl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/identitykey"
	"github.com/lycaon/lycaon/pkg/api"
)

type approvalPreparationKey struct{}
type approvalAnswersKey struct{}

// PreparedApproval holds a review pending invocation-wide approval.
type PreparedApproval struct {
	Request CheckpointRequest
}

func (*PreparedApproval) Error() string { return "approval prepared for invocation review" }

func IsPreparedApproval(err error) bool {
	var prepared *PreparedApproval
	return errors.As(err, &prepared)
}

func WithApprovalPreparation(ctx context.Context) context.Context {
	return context.WithValue(ctx, approvalPreparationKey{}, true)
}

func ApprovalPreparing(ctx context.Context) bool {
	preparing, _ := ctx.Value(approvalPreparationKey{}).(bool)
	return preparing
}

// PrepareApproval returns a typed suspension only inside invocation preparation.
func PrepareApproval(ctx context.Context, req CheckpointRequest) error {
	if !ApprovalPreparing(ctx) {
		return nil
	}
	if req.ApprovalPlan == nil || req.ProposedAction == nil || req.Decision == nil {
		return fmt.Errorf("capability preparation requires a complete approval plan")
	}
	if err := req.ApprovalPlan.Validate(); err != nil {
		return err
	}
	return &PreparedApproval{Request: req}
}

// WithPreparedApprovalAnswer binds a decision to this invocation’s reviewed subjects.
func WithPreparedApprovalAnswer(ctx context.Context, prepared []*PreparedApproval, final *CheckpointResponse) context.Context {
	answers := map[identitykey.Key]*CheckpointResponse{}
	for _, review := range prepared {
		if key := preparedApprovalKey(review.Request.ProposedAction, review.Request.ApprovalPlan); key != "" {
			answers[key] = final
		}
	}
	return context.WithValue(ctx, approvalAnswersKey{}, answers)
}

func HasPreparedApprovalAnswers(ctx context.Context) bool {
	return ctx.Value(approvalAnswersKey{}) != nil
}

func PreparedApprovalAnswer(ctx context.Context, action *ProposedAction, plan *ApprovalPlan) (*CheckpointResponse, bool) {
	answers, _ := ctx.Value(approvalAnswersKey{}).(map[identitykey.Key]*CheckpointResponse)
	answer, ok := answers[preparedApprovalKey(action, plan)]
	return answer, ok
}

func preparedApprovalKey(action *ProposedAction, plan *ApprovalPlan) identitykey.Key {
	if action == nil || plan == nil {
		return ""
	}
	key := CapabilityApprovalKey(*action, plan)
	if key == "" {
		return ""
	}
	session, err := identitykey.Of(action.Scope.SessionID)
	if err != nil {
		return ""
	}
	details, err := json.Marshal(struct {
		Reasons       []api.ApprovalGate
		ApprovalRules []ApprovalRuleMatch
	}{plan.Reasons, plan.Presentation.ApprovalRules})
	if err != nil {
		return ""
	}
	return key.With(session.String(), action.Invocation.ActionID, string(details)).Digest("")
}

// CapabilityApprovalKey separates different held subsets of one invocation.
func CapabilityApprovalKey(action ProposedAction, plan *ApprovalPlan) identitykey.Key {
	if plan == nil {
		return ""
	}
	subject, err := json.Marshal(plan.Subject)
	if err != nil {
		return ""
	}
	return GrantKey(action).With(string(subject)).Digest("capabilities_")
}
