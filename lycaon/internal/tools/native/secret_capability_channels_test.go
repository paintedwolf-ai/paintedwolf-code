package native

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

func TestResolveSecretTurnChannelsUsesLiveContractsStructurally(t *testing.T) {
	t.Parallel()

	// Unknown / empty reach exposes no channels.
	if ch := resolveSecretTurnChannels(toolreach.Request{}); len(ch.commandTools) != 0 || ch.hasTerminalOpen || ch.hasTerminalSend || ch.hasArgumentTool {
		t.Fatalf("unknown reach exposed channels: %+v", ch)
	}

	// Full live reach selects command, terminal_open, and argument channels from live contracts.
	full := toolreach.Offered([]string{"verify", "command", "terminal_open", "write"})
	gotFull := resolveSecretTurnChannels(full)
	if !slices.Equal(gotFull.commandTools, []string{"command", "verify"}) || !gotFull.hasTerminalOpen || gotFull.hasTerminalSend || !gotFull.hasArgumentTool {
		t.Fatalf("full live reach = %+v, want commandTools=[command verify] hasTerminalOpen=true hasArgumentTool=true", gotFull)
	}

	// Deferred tools do not satisfy immediate callable channels.
	deferred := toolreach.Freeze([]string{"request_tools"}, toolsurface.Compile([]string{"request_tools"}, []string{"command", "terminal_open", "write"}))
	if ch := resolveSecretTurnChannels(deferred); len(ch.commandTools) != 0 || ch.hasTerminalOpen || ch.hasTerminalSend || ch.hasArgumentTool {
		t.Fatalf("deferred tools exposed immediate channels: %+v", ch)
	}

	// Retired tools (without live contracts) and unknown/non-secret tools expose zero channels.
	retiredAndMissing := toolreach.Offered([]string{"edit", "replace_lines", "jq_edit", "nonexistent_tool", "secret_list"})
	if ch := resolveSecretTurnChannels(retiredAndMissing); len(ch.commandTools) != 0 || ch.hasTerminalOpen || ch.hasTerminalSend || ch.hasArgumentTool {
		t.Fatalf("retired/missing/non-secret tools exposed channels: %+v", ch)
	}

	// terminal_send alone selects only hasTerminalSend.
	termSend := toolreach.Offered([]string{"terminal_send"})
	gotSend := resolveSecretTurnChannels(termSend)
	if len(gotSend.commandTools) != 0 || gotSend.hasTerminalOpen || !gotSend.hasTerminalSend || gotSend.hasArgumentTool {
		t.Fatalf("terminal_send reach = %+v, want only hasTerminalSend=true", gotSend)
	}
}
