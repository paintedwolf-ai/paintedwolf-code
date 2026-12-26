package invocation

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// Begin records a call before control crosses into its subsystem owner.
func (r *SQLRecorder) Begin(ctx context.Context, in Start) (*api.InvocationReceipt, error) {
	if r == nil || r.queries == nil {
		return nil, fmt.Errorf("invocation recorder is not configured")
	}
	if strings.TrimSpace(in.ProjectID) == "" || strings.TrimSpace(in.SessionID) == "" ||
		strings.TrimSpace(in.ToolCallID) == "" || strings.TrimSpace(in.ToolName) == "" {
		return nil, fmt.Errorf("invocation identity is incomplete")
	}
	if strings.TrimSpace(in.Contract.Owner) == "" {
		return nil, fmt.Errorf("invocation contract subsystem owner is required")
	}
	argsDigest, err := ToolArgsDigest(in.ToolName, in.Args)
	if err != nil {
		return nil, err
	}
	started := time.Now().UTC()
	id := uuid.NewString()
	params := db.CreateInvocationReceiptParams{
		ID: id, ProjectID: in.ProjectID, SessionID: in.SessionID,
		AssistantMessageID: nullableString(in.AssistantMessageID), ToolCallID: in.ToolCallID,
		ToolName: in.ToolName, ContractDigest: in.Contract.Digest(), ArgsDigest: argsDigest,
		Owner: in.Contract.Owner, Lifecycle: in.Contract.Lifecycle.String(),
		Reversibility: in.Contract.Reversibility.String(), EvidencePolicy: string(in.Contract.Evidence()),
		RecoveryPolicy: string(in.Contract.Recovery()), StartedAt: started.Format(time.RFC3339Nano),
	}
	err = db.InTx(ctx, r.database, r.queries, nil, func(q *db.Queries, _ *sql.Tx) error {
		if err := q.CreateInvocationReceipt(ctx, params); err != nil {
			return err
		}
		return q.BindWatchInvocation(ctx, in.SessionID, in.AssistantMessageID, in.ToolCallID)
	})
	if err != nil {
		return nil, fmt.Errorf("begin invocation receipt: %w", err)
	}
	return &api.InvocationReceipt{
		ID: id, Tool: in.ToolName, ToolCallID: in.ToolCallID,
		ContractDigest: in.Contract.Digest(), ArgsDigest: argsDigest,
		Owner: in.Contract.Owner, Lifecycle: in.Contract.Lifecycle.String(),
		Reversibility: in.Contract.Reversibility.String(), EvidencePolicy: string(in.Contract.Evidence()),
		RecoveryPolicy: string(in.Contract.Recovery()), Status: api.InvocationStatusRunning,
		Invoked:  api.InvocationInvokedPtr(false),
		Evidence: api.InvocationEvidence{Kind: "pending"}, StartedAt: started,
	}, nil
}
