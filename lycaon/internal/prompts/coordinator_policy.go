package prompts

import (
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
)

// LaneSyncTool reports whether toolName is an inline survey tool or operation.
func LaneSyncTool(toolName string) bool {
	if toolcontract.IsClass(toolName, toolcontract.ClassInlineSurvey) {
		return true
	}
	contract, ok := toolcontract.Lookup(strings.TrimSpace(strings.ToLower(toolName)))
	if !ok || contract.Lifecycle != toolcontract.LifecycleReadOnly {
		return false
	}
	return contract.Owner == toolcontract.OwnerFilesystem || contract.Owner == toolcontract.OwnerGit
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
