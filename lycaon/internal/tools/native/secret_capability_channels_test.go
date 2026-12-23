package native

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

func TestSecretChannelsForReachUsesLiveContracts(t *testing.T) {
	t.Parallel()

	// Unknown / empty reach exposes no channels.
	if ch := secretChannelsForReach(toolreach.Request{}); len(ch.ProgramTools) != 0 || ch.TerminalOpen || ch.TerminalSend || len(ch.ArgumentTools) != 0 {
		t.Fatalf("unknown reach exposed channels: %+v", ch)
	}

	// Full live reach selects command, terminal_open, and argument channels from live contracts.
	full := toolreach.Offered([]string{"verify", "command", "terminal_open", "write"})
	gotFull := secretChannelsForReach(full)
	if !slices.Equal(gotFull.ProgramTools, []string{"command", "verify"}) || !gotFull.TerminalOpen || gotFull.TerminalSend || len(gotFull.ArgumentTools) == 0 {
		t.Fatalf("full live reach = %+v, want ProgramTools=[command verify] TerminalOpen and ArgumentTools", gotFull)
	}

	// Deferred tools do not satisfy immediate callable channels.
	deferred := toolreach.Freeze([]string{"request_tools"}, toolsurface.Compile([]string{"request_tools"}, []string{"command", "terminal_open", "write"}))
	if ch := secretChannelsForReach(deferred); len(ch.ProgramTools) != 0 || ch.TerminalOpen || ch.TerminalSend || len(ch.ArgumentTools) != 0 {
		t.Fatalf("deferred tools exposed immediate channels: %+v", ch)
	}

	// Retired tools (without live contracts) and unknown/non-secret tools expose zero channels.
	retiredAndMissing := toolreach.Offered([]string{"edit", "replace_lines", "jq_edit", "nonexistent_tool", "secret_list"})
	if ch := secretChannelsForReach(retiredAndMissing); len(ch.ProgramTools) != 0 || ch.TerminalOpen || ch.TerminalSend || len(ch.ArgumentTools) != 0 {
		t.Fatalf("retired/missing/non-secret tools exposed channels: %+v", ch)
	}

	// terminal_send alone selects only TerminalSend.
	termSend := toolreach.Offered([]string{"terminal_send"})
	gotSend := secretChannelsForReach(termSend)
	if len(gotSend.ProgramTools) != 0 || gotSend.TerminalOpen || !gotSend.TerminalSend || len(gotSend.ArgumentTools) != 0 {
		t.Fatalf("terminal_send reach = %+v, want only TerminalSend", gotSend)
	}
}
