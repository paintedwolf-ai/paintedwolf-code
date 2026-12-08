package prompts

import (
	"sort"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// LaneSyncTool reports whether toolName is an inline survey tool or operation.
func LaneSyncTool(toolName string) bool {
	return toolcontract.IsClass(toolName, toolcontract.ClassInlineSurvey)
}

// LaneSyncTools filters visible inline survey tools.
func LaneSyncTools(visibleTools []string) []string {
	var out []string
	for _, name := range visibleTools {
		if LaneSyncTool(name) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}
