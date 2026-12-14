package prompts

import (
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
func publishVisualShowFacts(visPub *ReaderSourcePublisher, offered, requestable []string) error {
	set := toolNameSet(offered)
	loadable := toolNameSet(requestable)
	page := anyPresent(visualShowPageTools, set)
	terminal := anyPresent(visualShowTerminalTools, set)
	canRequest := set[toolcontract.ToolRequestTools] && (hasMutationRole(set) || hasMutationRole(loadable))
	needsRequest := !page && canRequest && anyPresent(visualShowPageTools, loadable)
	terminalNeedsRequest := canRequest && !set[toolcontract.ToolTerminalOpen] && allPresent(visualShowHeldTerminalTools, loadable)
	return firstErr(
		PublishReaderScalar(visPub, ReaderFactVisualShowPage, page),
		PublishReaderScalar(visPub, ReaderFactVisualShowTerminal, terminal),
		PublishReaderScalar(visPub, ReaderFactVisualShowNeedsRequest, needsRequest),
		PublishReaderScalar(visPub, ReaderFactVisualShowTerminalNeedsRequest, terminalNeedsRequest),
		PublishReaderScalar(visPub, ReaderFactVisualShowAvailable, page || terminal || needsRequest || terminalNeedsRequest),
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
