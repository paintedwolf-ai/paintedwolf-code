package contractfixture

import (
	"context"

	"github.com/lycaon/lycaon/internal/invocation"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type FixedInvocationRecorder struct {
	Items         []wire.InvocationReceipt
	BySession     map[string][]wire.InvocationReceipt
	LastSessionID string
	LastCursor    string
	LastLimit     int
}

func (r *FixedInvocationRecorder) itemsFor(sessionID string) []wire.InvocationReceipt {
	if r.BySession != nil {
		return r.BySession[sessionID]
	}
	return r.Items
}

func (r *FixedInvocationRecorder) ListSession(_ context.Context, sessionID string) ([]wire.InvocationReceipt, error) {
	r.LastSessionID = sessionID
	return r.itemsFor(sessionID), nil
}

func (r *FixedInvocationRecorder) ListSessionPage(_ context.Context, sessionID string, cursor string, limit int) (wire.InvocationReceiptList, error) {
	r.LastSessionID = sessionID
	r.LastCursor = cursor
	r.LastLimit = limit
	items := r.itemsFor(sessionID)
	if cursor != "" {
		found := false
		for i, item := range items {
			if item.ID == cursor {
				items = items[i+1:]
				found = true
				break
			}
		}
		if !found {
			items = nil
		}
	}
	var nextCursor string
	if limit > 0 && len(items) > limit {
		nextCursor = items[limit-1].ID
		items = items[:limit]
	}
	return wire.InvocationReceiptList{Invocations: items, NextCursor: nextCursor}, nil
}

func (*FixedInvocationRecorder) Settle(context.Context, string, invocation.Settlement) (*wire.InvocationReceipt, error) {
	return nil, nil
}

func (*FixedInvocationRecorder) Begin(context.Context, invocation.Start) (*wire.InvocationReceipt, error) {
	return nil, nil
}
func (*FixedInvocationRecorder) MarkStarted(context.Context, string) error       { return nil }
func (*FixedInvocationRecorder) InterruptRunning(context.Context) (int64, error) { return 0, nil }

func (*FixedInvocationRecorder) InterruptedCallRan(context.Context, string) (*bool, error) {
	return nil, nil
}
