package prompts

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/toolpresentation"
)

var (
	visualShowPageTools         = []string{"capture_page", "page_open"}
	visualShowTerminalTools     = []string{"command", "terminal_open", "terminal_snapshot"}
	visualShowHeldTerminalTools = []string{"terminal_open", "terminal_snapshot"}
)

// fillVisualShowFacts sets visual capture availability and requestable flags
// from offered and requestable tool sets. Requestable flags require request_tools
// and a mutation-capable agent.
func fillVisualShowFacts(offered, requestable []string, f *ReaderFacts, deps *factToolRecorder) {
	if f == nil {
		return
	}
	set := toolNameSet(offered)
	loadable := toolNameSet(requestable)
	pageTools := orderedEnabledTools(visualShowPageTools, set)
	terminalTools := orderedEnabledTools(visualShowTerminalTools, set)
	page := len(pageTools) > 0
	terminal := len(terminalTools) > 0
	canRequest := set["request_tools"] && (hasMutationRole(set) || hasMutationRole(loadable))
	needsRequest := !page && canRequest && anyPresent(visualShowPageTools, loadable)
	terminalNeedsRequest := canRequest && !set["terminal_open"] && allPresent(visualShowHeldTerminalTools, loadable)
	f.VisualShowPage = deps.bool("visual_show_page", page, pageTools...)
	f.VisualShowTerminal = deps.bool("visual_show_terminal", terminal, terminalTools...)
	f.VisualShowNeedsRequest = deps.bool("visual_show_needs_request", needsRequest, "request_tools")
	f.VisualShowTerminalNeedsRequest = deps.bool("visual_show_terminal_needs_request", terminalNeedsRequest, "request_tools")
	availContributors := slices.Concat(pageTools, terminalTools)
	if needsRequest || terminalNeedsRequest {
		availContributors = append(availContributors, "request_tools")
	}
	f.VisualShowAvailable = deps.bool("visual_show_available", page || terminal || needsRequest || terminalNeedsRequest, availContributors...)
}

func allPresent(names []string, set map[string]bool) bool {
	for _, name := range names {
		if !set[name] {
			return false
		}
	}
	return true
}

func hasMutationRole(set map[string]bool) bool {
	for name := range set {
		if toolpresentation.Role(name) == "mutation" {
			return true
		}
	}
	return false
}

func toolNameSet(names []string) map[string]bool {
	out := make(map[string]bool, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name != "" {
			out[name] = true
		}
	}
	return out
}
