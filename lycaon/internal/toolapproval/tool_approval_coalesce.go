package toolapproval

import "github.com/lycaon/lycaon/internal/session/approvalstate"

// ToolApprovalCoalesce shares pending reviews across matching invocations.
type ToolApprovalCoalesce interface {
	Begin(chatSessionID, grantKey string) (approvalstate.ToolApprovalCoalesceBegin, string, uint64, error)
	RegisterPending(chatSessionID, grantKey string, reservationID uint64, checkpointID, toolCallID string) bool
	AbortMint(chatSessionID, grantKey string, reservationID uint64)
	ClearPending(chatSessionID, grantKey, checkpointID string)
	NoteJoin(chatSessionID, grantKey, toolCallID string) int
	JoinedCount(chatSessionID, grantKey string) int
	JoinedToolCallIDs(chatSessionID, grantKey string) []string
}
