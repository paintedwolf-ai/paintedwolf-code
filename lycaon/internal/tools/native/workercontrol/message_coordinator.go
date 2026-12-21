package workercontrol

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// MessageCoordinatorTool is the worker-to-coordinator message tool name.
const MessageCoordinatorTool = "message_coordinator"

// MessageRecords stores a worker's messages.
type MessageRecords interface {
	Self(context.Context, workerrecords.Actor) (workerrecords.Worker, error)
	AppendMessage(context.Context, workerrecords.Actor, workerrecords.Op, string, workerrecords.MessageSpec) (workerrecords.MessageReceipt, error)
}

// MessageCoordinatorDeps wires message_coordinator.
type MessageCoordinatorDeps struct {
	Records MessageRecords
	// NeedsReply wakes the coordinator for a running job's message.
	NeedsReply func(ctx context.Context, parentID, jobID string)
}

// MessageCoordinatorHandler records a message for the coordinator. The worker
// keeps running either way; needs_reply only wakes the coordinator.
func MessageCoordinatorHandler(deps MessageCoordinatorDeps) tools.ToolHandler {
	return func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		if tools.OutOfSessionScope(MessageCoordinatorTool, tctx) {
			return "", &toolrejection.ToolReject{Code: "MESSAGE_COORDINATOR_ADDRESSED_SESSION", Data: map[string]any{"tool": MessageCoordinatorTool}}
		}
		if deps.Records == nil {
			return "", fmt.Errorf("worker records required")
		}
		child := strings.TrimSpace(tctx.Identity.SessionID)
		parent := strings.TrimSpace(tctx.Identity.ParentSessionID)
		callID := strings.TrimSpace(tctx.Identity.ToolCallID)
		if child == "" || parent == "" || callID == "" {
			return "", fmt.Errorf("message_coordinator requires a worker session and tool call")
		}
		text := strings.TrimSpace(stringArg(args, "text"))
		if text == "" {
			return "", fmt.Errorf("text is required")
		}
		needsReply, _ := args["needs_reply"].(bool)
		replyTo, err := replyToArg(args)
		if err != nil {
			return "", err
		}
		actor := workerrecords.Actor{SessionID: child, Role: workerrecords.RoleWorker, PrincipalID: child}
		worker, err := deps.Records.Self(ctx, actor)
		if errors.Is(err, workerrecords.ErrWorkerNotFound) {
			return "", &toolrejection.ToolReject{Code: "MESSAGE_COORDINATOR_NO_WORKER", Data: map[string]any{"tool": MessageCoordinatorTool}}
		}
		if err != nil {
			return "", fmt.Errorf("resolve worker: %w", err)
		}
		var firstReply int64
		if len(replyTo) > 0 {
			firstReply = replyTo[0]
		}
		receipt, err := deps.Records.AppendMessage(ctx, actor, workerrecords.Op{ID: "message_coordinator:" + child + ":" + callID}, worker.ID,
			workerrecords.MessageSpec{Body: text, ReplyToSeq: firstReply, ReplyTo: replyTo, NeedsReply: needsReply})
		if errors.Is(err, workerrecords.ErrReplyUnknown) {
			return "", &toolrejection.ToolReject{Code: "MESSAGE_COORDINATOR_REPLY_UNKNOWN", Data: map[string]any{"reply_to": replyTo}}
		}
		if err != nil {
			return "", fmt.Errorf("store message: %w", err)
		}
		if needsReply && deps.NeedsReply != nil {
			if job := strings.TrimSpace(tctx.Identity.WorkerJobID); job != "" {
				deps.NeedsReply(ctx, parent, job)
			}
		}
		raw, err := literaljson.Marshal(map[string]any{"sent": true, "seq": receipt.Seq, "needs_reply": needsReply})
		if err != nil {
			return "", fmt.Errorf("encode message_coordinator ack: %w", err)
		}
		return string(raw), nil
	}
}

func replyToArg(args map[string]any) ([]int64, error) {
	raw, ok := args["reply_to"]
	if !ok || raw == nil {
		return nil, nil
	}
	if n, ok := positiveInt64(raw); ok {
		return []int64{n}, nil
	}
	switch v := raw.(type) {
	case []any:
		if len(v) == 0 {
			return nil, fmt.Errorf("reply_to must be a positive message number or a non-empty list of positive message numbers")
		}
		out := make([]int64, 0, len(v))
		for _, item := range v {
			n, ok := positiveInt64(item)
			if !ok {
				return nil, fmt.Errorf("reply_to must be a positive message number or a non-empty list of positive message numbers")
			}
			out = append(out, n)
		}
		return out, nil
	case []int64:
		if len(v) == 0 {
			return nil, fmt.Errorf("reply_to must be a positive message number or a non-empty list of positive message numbers")
		}
		for _, n := range v {
			if n < 1 {
				return nil, fmt.Errorf("reply_to must be a positive message number or a non-empty list of positive message numbers")
			}
		}
		return append([]int64(nil), v...), nil
	default:
		return nil, fmt.Errorf("reply_to must be a positive message number or a non-empty list of positive message numbers")
	}
}

func positiveInt64(raw any) (int64, bool) {
	switch v := raw.(type) {
	case float64:
		if v < 1 || v != float64(int64(v)) {
			return 0, false
		}
		return int64(v), true
	case int:
		if v < 1 {
			return 0, false
		}
		return int64(v), true
	case int64:
		if v < 1 {
			return 0, false
		}
		return v, true
	default:
		return 0, false
	}
}
