package native

import "github.com/lycaon/lycaon/pkg/api"

// EndsTurn reports whether the call ended or parked its turn. A record row does
// so whatever became of the rest of its call.
func EndsTurn(result *api.ToolResult) bool {
	return result != nil && result.TurnEffect != nil
}
