package assembly

import (
	"encoding/json"
	"reflect"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// A just-settled update carries the authoritative request snapshot in its result.
// Keep the standing copy when the receipt was shortened or host state advanced.
func progressSnapshotForTurn(current string, history []api.Message) string {
	if current == "" || len(history) < 2 {
		return current
	}
	message := history[len(history)-1]
	result := message.ToolResult
	if message.Role != api.MessageRoleTool || result == nil || result.Tool != "update_progress" || result.Outcome != api.ToolResultOutcomeCompleted {
		return current
	}
	assistant := history[len(history)-2]
	if assistant.Role != api.MessageRoleAssistant || result.ToolCallID == "" {
		return current
	}
	for _, call := range assistant.ToolCalls {
		if call.ID == result.ToolCallID && call.Name == result.Tool {
			content := message.Content
			if content == "" {
				content = result.Content
			}
			var receipt struct {
				Snapshot json.RawMessage `json:"snapshot"`
			}
			if json.Unmarshal([]byte(content), &receipt) == nil && sameProgressSnapshot(current, receipt.Snapshot) {
				return ""
			}
			break
		}
	}
	return current
}

func sameProgressSnapshot(current string, received json.RawMessage) bool {
	if len(received) == 0 {
		return false
	}
	var expected, actual map[string]any
	read := json.NewDecoder(strings.NewReader(current))
	read.UseNumber()
	receipt := json.NewDecoder(strings.NewReader(string(received)))
	receipt.UseNumber()
	return read.Decode(&expected) == nil && receipt.Decode(&actual) == nil && expected != nil && reflect.DeepEqual(expected, actual)
}
