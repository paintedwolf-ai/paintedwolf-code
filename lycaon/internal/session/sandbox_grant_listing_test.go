package session

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
)

type chatGrantRecorder struct {
	hitl.CheckpointManager
	sources []string
}

func (r *chatGrantRecorder) RecordChatGrant(_ context.Context, sourceID string, _ hitl.ApprovalGrant) error {
	r.sources = append(r.sources, sourceID)
	return nil
}

func TestAutoChatGrantRecordsItsSourceCall(t *testing.T) {
	recorder := &chatGrantRecorder{}
	b := &WriteRootCheckpointBroker{Checkpoints: recorder}
	b.persistAutoChatGrant(context.Background(), " call_1 ", hitl.ApprovalGrant{ID: "g"})
	b.persistAutoChatGrant(context.Background(), "", hitl.ApprovalGrant{ID: "g"})
	if len(recorder.sources) != 2 || recorder.sources[0] != "auto:call_1" || recorder.sources[1] != "auto" {
		t.Fatalf("recorded sources = %v, want [auto:call_1 auto]", recorder.sources)
	}
	(*WriteRootCheckpointBroker)(nil).persistAutoChatGrant(context.Background(), "x", hitl.ApprovalGrant{})
	(&WriteRootCheckpointBroker{}).persistAutoChatGrant(context.Background(), "x", hitl.ApprovalGrant{})
}

func TestSessionGrantListsWithoutRuntimesAreEmpty(t *testing.T) {
	ctx := context.Background()
	for _, b := range []*WriteRootCheckpointBroker{nil, {}} {
		if b.SessionWriteRoots(ctx, "s", "") != nil || b.SessionExactWriteGrants(ctx, "s", "") != nil ||
			b.SessionWriteRootsForProject(ctx, "s", "", "p") != nil || b.SessionReadPaths(ctx, "s", "") != nil ||
			b.SessionReadPathsForProject(ctx, "s", "", "p") != nil {
			t.Fatalf("broker %v returned grants without a runtime", b)
		}
	}
	if got := (&WriteRootCheckpointBroker{}).sessionProjectID(ctx, "root"); got != "" {
		t.Fatalf("sessionProjectID without a store = %q", got)
	}
}
