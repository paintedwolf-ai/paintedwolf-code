package hitl

import (
	"context"
	"testing"
)

func TestRecordChatGrantRequiresIdentity(t *testing.T) {
	if err := (*ApprovalAuthority)(nil).RecordChatGrant(context.Background(), "cp", ApprovalGrant{}); err != nil {
		t.Fatalf("nil authority RecordChatGrant() = %v", err)
	}
	m := &ApprovalAuthority{store: &SQLStore{}}
	for _, grant := range []ApprovalGrant{
		{ID: "g", Scope: ApprovalGrantScopeChat},
		{ID: " ", Scope: ApprovalGrantScopeChat, ChatSessionID: "chat"},
		{ID: "g", ChatSessionID: "chat"},
	} {
		if err := m.RecordChatGrant(context.Background(), "cp", grant); err == nil {
			t.Fatalf("RecordChatGrant(%+v) = %v, want incomplete identity", grant, err)
		}
	}
}
