package promptloop

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/pkg/api"
)

// A pending row introduced in the current human turn can supply the next task.
// Require a subsequent observable check in that same human instruction.
func settledProgressPlan(history []api.Message, sessionID string) (*api.Message, string) {
	var result *api.ToolResult
	var human *api.Message
	for i := len(history) - 1; i >= 0; i-- {
		m := &history[i]
		if m.Role == api.MessageRoleUser && (m.Origin == "" || m.Origin == api.MessageOriginUser) {
			human = m
			break
		}
		if m.Role == api.MessageRoleTool && result == nil {
			result = m.ToolResult
			if result == nil || result.Tool != "update_progress" {
				return nil, ""
			}
		}
	}
	if human == nil || human.ID == "" || result == nil || result.Invocation == nil {
		return nil, ""
	}
	inv := result.Invocation
	if inv.ID == "" || !inv.Invoked || inv.Status != api.InvocationStatusCompleted || inv.Failure != nil || inv.Tool != result.Tool || inv.ToolCallID == "" || inv.ToolCallID != result.ToolCallID || inv.Owner != "progress" {
		return nil, ""
	}
	var ack struct {
		Added    []string                 `json:"added_item_ids"`
		Snapshot progress.RequestSnapshot `json:"snapshot"`
	}
	if json.Unmarshal([]byte(result.Content), &ack) != nil || ack.Snapshot.ScopeSessionID != sessionID {
		return nil, ""
	}
	check := ""
	for _, clause := range strings.Split(human.Content, ". ") {
		words := recoveryWords(strings.ToLower(clause))
		if len(words) >= 3 && (slices.ContainsFunc(words, observableCheckWord) || words[0] == "report") {
			check = strings.TrimSpace(clause)
		}
	}
	if check == "" || len(check) > 400 {
		return nil, ""
	}
	for _, row := range ack.Snapshot.Rows {
		if row.State != progress.ProgressStatePending {
			continue
		}
		if !slices.Contains(ack.Added, row.ID) || len(row.Label) > 240 || !humanRecoveryTarget(human.Content, recoveryWords(row.Label)) {
			return nil, ""
		}
		data, _ := json.Marshal(struct {
			Row   string `json:"settled_progress_row"`
			Task  string `json:"recorded_task"`
			Check string `json:"user_requested_check"`
		}{row.ID, row.Label, check})
		return &api.Message{Role: api.MessageRoleSystem, Origin: api.MessageOriginHost, Authority: api.ContentAuthorityNone, Visibility: api.MessageVisibilityInternal, Content: string(data)}, inv.ID
	}
	return nil, ""
}
