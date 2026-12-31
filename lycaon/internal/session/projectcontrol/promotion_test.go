package projectcontrol

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

type promotionSessions struct {
	Sessions
	mode api.SessionMode
}

func (p promotionSessions) Get(_ context.Context, id string) (*api.Session, error) {
	mode := p.mode
	if mode == "" {
		mode = api.SessionModeAgent
	}
	return &api.Session{ID: id, Mode: mode}, nil
}

type promotionFixture struct {
	rows                 []api.Message
	reconciles, promotes int
}

func (f *promotionFixture) Reconcile(context.Context, string)                { f.reconciles++ }
func (*promotionFixture) RoundComplete(context.Context, string) bool         { return true }
func (f *promotionFixture) MaybePromote(context.Context, string)             { f.promotes++ }
func (*promotionFixture) ActiveWorkflowRunID(context.Context, string) string { return "run" }
func (f *promotionFixture) AppendPlain(_ context.Context, _ string, m ...api.Message) error {
	f.rows = append(f.rows, m...)
	return nil
}
func (*promotionFixture) GiveUpOverlay(_ context.Context, id, _ string, _ func([]string) error) (api.OverlayRejectOutcome, error) {
	return api.OverlayRejectOutcome{OverlayID: id}, nil
}
func (*promotionFixture) DiscardUnreadable(context.Context, string, string) error { return nil }
func (*promotionFixture) LeftByInterruptedMerge(context.Context, string) ([]string, error) {
	return nil, nil
}

func (*promotionFixture) DiscardUnreadable(context.Context, string, string) error { return nil }

func TestRejectionRecordsAHostEvent(t *testing.T) {
	f := &promotionFixture{}
	s := New(promotionSessions{}, nil, nil, f, f, f, f)
	s.SetOpenChanges(f)
	if _, err := s.GiveUpChange(t.Context(), "session", "overlay", "human refused", nil); err != nil {
		t.Fatalf("operation failed: %v", err)
	}
	if f.reconciles != 2 || f.promotes != 1 || len(f.rows) != 1 {
		t.Fatalf("effects=%+v", f)
	}
	row := f.rows[0]
	if row.WorkflowRunID != "run" || row.Role != api.MessageRoleTool || row.ToolResult == nil || row.ToolResult.Outcome != api.ToolResultOutcomeCompleted {
		t.Fatalf("event=%+v", row)
	}
}
