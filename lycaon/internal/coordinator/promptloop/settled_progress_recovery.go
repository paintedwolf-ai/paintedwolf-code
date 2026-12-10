package promptloop

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// A pending row introduced in the current human turn can supply the next task.
// Require a subsequent observable check in that same human instruction.
func settledProgressBasis(history []api.Message, sessionID, openingUserMessageID string) (*api.Message, string, []progress.Row) {
	var resultMessage *api.Message
	var human *api.Message
	for i := len(history) - 1; i >= 0; i-- {
		m := &history[i]
		if m.Role == api.MessageRoleUser {
			human = m
			break
		}
		if m.Role == api.MessageRoleTool && resultMessage == nil {
			resultMessage = m
			if m.ToolResult == nil || m.ToolResult.Tool != "update_progress" || api.NormalizeMessageProvenance(*m).Origin != api.MessageOriginTool {
				return nil, "", nil
			}
		}
	}
	if human == nil || openingUserMessageID == "" || human.ID != openingUserMessageID || resultMessage == nil || resultMessage.ToolResult.Invocation == nil {
		return nil, "", nil
	}
	result := resultMessage.ToolResult
	inv := result.Invocation
	if resultMessage.ID == "" || inv.Evidence.Kind != string(toolcontract.EvidenceCommit) || inv.Evidence.Ref != resultMessage.ID {
		return nil, "", nil
	}
	if inv.ID == "" || !inv.Invoked || inv.Status != api.InvocationStatusCompleted || inv.Failure != nil || inv.Tool != result.Tool || inv.ToolCallID == "" || inv.ToolCallID != result.ToolCallID || inv.Owner != "progress" {
		return nil, "", nil
	}
	var ack struct {
		Added    []string                 `json:"added_item_ids"`
		Snapshot progress.RequestSnapshot `json:"snapshot"`
	}
	if json.Unmarshal([]byte(result.Content), &ack) != nil || ack.Snapshot.ScopeSessionID != sessionID {
		return nil, "", nil
	}
	instruction := api.MessageUserInstructionContent(*human)
	operation, check, ok := strings.Cut(instruction, ". ")
	check = strings.TrimSpace(check)
	words := recoveryWords(strings.ToLower(check))
	if !ok || len(words) < 3 || len(check) > 400 || (!observableCheckWord(words[0]) && words[0] != "report") {
		return nil, "", nil
	}
	var candidate *progress.Row
	for i := range ack.Snapshot.Rows {
		row := &ack.Snapshot.Rows[i]
		if row.State != progress.ProgressStatePending {
			continue
		}
		matches := matchesRequestedProgress(operation, row.Label)
		if candidate != nil {
			if matches {
				return nil, "", nil
			}
			continue
		}
		// Preserve the board's order. A later matching row cannot override the first pending prerequisite.
		if !matches || row.ID == "" || !slices.Contains(ack.Added, row.ID) || len(row.Label) > 240 {
			return nil, "", nil
		}
		candidate = row
	}
	if candidate == nil {
		return nil, "", nil
	}
	row := candidate
	data, err := json.Marshal(struct {
		Row   string `json:"settled_progress_row"`
		Task  string `json:"recorded_task"`
		Check string `json:"user_requested_check"`
	}{row.ID, row.Label, check})
	if err != nil {
		return nil, "", nil
	}
	return &api.Message{Role: api.MessageRoleSystem, Origin: api.MessageOriginHost, Authority: api.ContentAuthorityNone, Visibility: api.MessageVisibilityInternal, Content: string(data)}, inv.ID, ack.Snapshot.Rows
}

// Require both the requested verb and a named resource or literal shared by the row and human operation.
func matchesRequestedProgress(operation, label string) bool {
	operationWords := recoveryWords(operation)
	rowWords := recoveryWords(label)
	if len(rowWords) == 0 {
		return false
	}
	verb := strings.ToLower(rowWords[0])
	switch verb {
	case "write", "print", "create", "save", "read", "inspect", "list", "check", "test", "run":
	default:
		return false
	}
	if !slices.ContainsFunc(operationWords, func(word string) bool { return strings.EqualFold(word, verb) }) {
		return false
	}
	for _, word := range rowWords[1:] {
		if len(word) >= 3 && strings.ContainsAny(word, "/._-") && slices.Contains(operationWords, word) {
			return true
		}
	}
	return false
}
