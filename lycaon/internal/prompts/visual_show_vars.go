package prompts

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolpresentation"
)

var (
	visualShowPageTools         = toolcontract.ClassMembers(toolcontract.ClassPageView)
	visualShowHeldTerminalTools = toolcontract.ClassMembers(toolcontract.ClassHeldTerminalView)
	visualShowTerminalTools     = append([]string{toolcontract.ToolCommand}, visualShowHeldTerminalTools...)
)

// publishVisualShowFacts publishes visual capture availability and requestable flags
// from offered and requestable tool sets. Requestable flags require request_tools
// and a mutation-capable agent.
func publishVisualShowFacts(visPub *ReaderSourcePublisher, offered, requestable []string, deps *factToolRecorder) error {
	set := toolNameSet(offered)
	loadable := toolNameSet(requestable)
	pageTools := orderedEnabledTools(visualShowPageTools, set)
	terminalTools := orderedEnabledTools(visualShowTerminalTools, set)
	page := len(pageTools) > 0
	terminal := len(terminalTools) > 0
	canRequest := set[toolcontract.ToolRequestTools] && (hasMutationRole(set) || hasMutationRole(loadable))
	needsRequest := !page && canRequest && anyPresent(visualShowPageTools, loadable)
	terminalNeedsRequest := canRequest && !set[toolcontract.ToolTerminalOpen] && allPresent(visualShowHeldTerminalTools, loadable)
	availContributors := slices.Concat(pageTools, terminalTools)
	if needsRequest || terminalNeedsRequest {
		availContributors = append(availContributors, toolcontract.ToolRequestTools)
	}
	return firstErr(
		PublishReaderScalar(visPub, ReaderFactVisualShowPage, deps.bool("visual_show_page", page, pageTools...)),
		PublishReaderScalar(visPub, ReaderFactVisualShowTerminal, deps.bool("visual_show_terminal", terminal, terminalTools...)),
		PublishReaderScalar(visPub, ReaderFactVisualShowNeedsRequest, deps.bool("visual_show_needs_request", needsRequest, toolcontract.ToolRequestTools)),
		PublishReaderScalar(visPub, ReaderFactVisualShowTerminalNeedsRequest, deps.bool("visual_show_terminal_needs_request", terminalNeedsRequest, toolcontract.ToolRequestTools)),
		PublishReaderScalar(visPub, ReaderFactVisualShowAvailable, deps.bool("visual_show_available", page || terminal || needsRequest || terminalNeedsRequest, availContributors...)),
	)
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

func anyPresent(names []string, set map[string]bool) bool {
	for _, name := range names {
		if set[name] {
			return true
		}
	}
	return false
}
