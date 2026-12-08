package prompts

import (
	"cmp"
	"slices"

	"github.com/lycaon/lycaon/internal/toolpresentation"
)

// CheckIn is a tool that reaches the coordinator, with the chat item its
// presentation catalog entry declares (note or question).
type CheckIn struct {
	Tool     string
	ChatItem string
}

// CheckIns lists the tools that the bundled presentation catalog declares a
// chat item for, in tool name order.
func CheckIns(tools []string) []CheckIn {
	return CheckInsFrom(tools, toolpresentation.ChatItems())
}

// CheckInsFrom lists the tools that chatItems declares, in tool name order.
func CheckInsFrom(tools []string, chatItems map[string]string) []CheckIn {
	var out []CheckIn
	for _, tool := range tools {
		if item := chatItems[tool]; item != "" {
			out = append(out, CheckIn{Tool: tool, ChatItem: item})
		}
	}
	slices.SortFunc(out, func(a, b CheckIn) int { return cmp.Compare(a.Tool, b.Tool) })
	return slices.CompactFunc(out, func(a, b CheckIn) bool { return a.Tool == b.Tool })
}

// CheckInVars is the template form of check-ins.
func CheckInVars(checkIns []CheckIn) []map[string]any {
	out := make([]map[string]any, len(checkIns))
	for i, c := range checkIns {
		out[i] = map[string]any{"tool": c.Tool, "chat_item": c.ChatItem}
	}
	return out
}
