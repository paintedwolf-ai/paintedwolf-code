package toolvocabtest

import (
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// ReaderHolding is a declared one-root Reader offering the tools held marks
// true. Command reach marks in held set the command profile's effects.
func ReaderHolding(held map[string]bool) (prompts.Reader, error) {
	profileID := "worker"
	if held["task"] {
		profileID = prompts.CoordinatorProfileID
	}
	tools := make(map[string]bool, len(held))
	var offered []string
	for name, ok := range held {
		if !ok || (strings.HasPrefix(name, toolcontract.ReachCommandDeniedPrefix) || strings.HasPrefix(name, toolcontract.ReachCommandFormPrefix) || name == toolcontract.ReachCommandFormsOnly || slices.Contains(toolcontract.ReachCommandMarks(), name)) {
			continue
		}
		tools[name] = true
		offered = append(offered, name)
	}
	sort.Strings(offered)
	return prompts.NewReader(prompts.HostFacts{
		Profiles:              []sandbox.ToolProfile{{ID: profileID, Tools: tools, CommandEffects: toolcontract.HeldCommandEffects(held)}},
		RootCount:             1,
		FolderDatabase:        true,
		HasGit:                true,
		WebSearch:             true,
		SessionMode:           "agent",
		CommandExternalHidden: held[toolcontract.ReachCommandExternalExec] && !held[toolcontract.ReachCommandExternalExecSelector],
	}, prompts.TurnProjection{ProfileID: profileID, Offered: offered, Declared: true})
}
