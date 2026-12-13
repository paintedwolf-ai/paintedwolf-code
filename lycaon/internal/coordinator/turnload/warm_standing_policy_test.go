package turnload

import (
	"slices"
	"strings"
	"testing"
)

// TestWarmTurnStandingDecision003Invariants exercises Decision 003 & PC04:
//   - 1 turn-open speculative prediction allowed,
//   - mid-turn speculative additions deferred until next turn open,
//   - 2 consecutive unavailability withdrawals + 1 policy revocation take effect
//     immediately on the next dispatch and are counted independently of
//     speculative decisions,
//   - explicit request_tools expansion takes effect immediately (without
//     resurrecting revoked tools),
//   - mid-turn failover records a typed ColdModelChanged event.
func TestWarmTurnStandingDecision003Invariants(t *testing.T) {
	l := NewLedger()
	all := []string{"command", "edit", "git_diff", "web_search", "mcp_alpha", "mcp_beta", "policy_tool"}

	// Cold turn 1 opens with command + edit + mcp_alpha + mcp_beta + policy_tool.
	l.BeginTurn("s1", opening("u1", Boundary{Cache: CacheCold, Reason: ColdFirstTurn}, all...), predict("command", "edit", "mcp_alpha", "mcp_beta", "policy_tool"))
	if got := standingNames(l, "s1"); got != "command,edit,mcp_alpha,mcp_beta,policy_tool" {
		t.Fatalf("cold turn 1 standing = %s", got)
	}

	// Warm turn 2 opens: 1 turn-open speculative addition (git_diff) is allowed.
	l.BeginTurn("s1", opening("u2", warm, all...), predict("git_diff"))
	if got := standingNames(l, "s1"); !strings.Contains(got, "git_diff") {
		t.Fatalf("warm turn-open prediction must join standing: %s", got)
	}
	if c := l.TurnCounters("s1"); c.SpeculativeDecisions != 1 || c.MandatoryWithdrawals != 0 {
		t.Fatalf("unexpected counters after turn open: %+v", c)
	}

	// Mid-turn speculative addition (web_search) MUST be deferred, NOT added!
	applied, deferred := l.AddSpeculative("s1", map[string]float64{"web_search": 0.9})
	if len(applied) != 0 || !slices.Equal(deferred, []string{"web_search"}) {
		t.Fatalf("mid-turn speculative addition must be deferred: applied=%v deferred=%v", applied, deferred)
	}
	if active := l.Active("s1"); active["web_search"] {
		t.Fatal("deferred speculative tool must not appear in offered standing tools")
	}

	// Two consecutive unavailability withdrawals within the SAME warm turn MUST
	// take effect immediately and be counted independently of speculative decisions!
	rem1 := l.Withdraw("s1", []string{"mcp_alpha"}, WithdrawalUnavailability)
	rem2 := l.Withdraw("s1", []string{"mcp_beta"}, WithdrawalUnavailability)
	if !slices.Equal(rem1, []string{"mcp_alpha"}) || !slices.Equal(rem2, []string{"mcp_beta"}) {
		t.Fatalf("consecutive unavailability withdrawals failed: rem1=%v rem2=%v", rem1, rem2)
	}
	// Policy revocation within the SAME warm turn MUST take effect immediately!
	rem3 := l.Withdraw("s1", []string{"policy_tool"}, WithdrawalPolicyRevocation)
	if !slices.Equal(rem3, []string{"policy_tool"}) {
		t.Fatalf("policy revocation failed: %v", rem3)
	}
	activeAfterWithdraw := l.Active("s1")
	for _, gone := range []string{"mcp_alpha", "mcp_beta", "policy_tool"} {
		if activeAfterWithdraw[gone] || l.Loadable("s1", gone) {
			t.Fatalf("withdrawn tool %q must not be offered or executable at next send", gone)
		}
	}
	if c := l.TurnCounters("s1"); c.SpeculativeDecisions != 1 || c.MandatoryWithdrawals != 3 {
		t.Fatalf("withdrawals must be counted independently of speculative decisions: %+v", c)
	}

	// Explicit request_tools for web_search takes effect immediately, while attempting
	// to request policy-revoked policy_tool is refused (not loadable).
	l.Activate("s1", []string{"web_search", "policy_tool"}, "need web lookup")
	activeAfterReq := l.Active("s1")
	if !activeAfterReq["web_search"] {
		t.Fatal("explicit request_tools grant must take effect immediately")
	}
	if activeAfterReq["policy_tool"] {
		t.Fatal("policy-revoked tool must never be resurrected by request_tools")
	}
	if c := l.TurnCounters("s1"); c.ExplicitExpansions != 1 || c.SpeculativeDecisions != 1 || c.MandatoryWithdrawals != 3 {
		t.Fatalf("unexpected counters after explicit request_tools: %+v", c)
	}

	// Mid-turn failover (ColdModelChanged) records typed failover event and replaces
	// speculative tools while preserving explicit requested tools.
	l.BeginTurn("s1", opening("u3", Boundary{Cache: CacheCold, Reason: ColdModelChanged}, "command", "edit", "web_search"), predict("command"))
	if got := standingNames(l, "s1"); got != "command,web_search" {
		t.Fatalf("failover standing = %s, want command,web_search", got)
	}
	events := l.ChangeEvents("s1")
	sawFailover := false
	for _, ev := range events {
		if ev.Kind == StandingChangeFailover && ev.Reason == string(ColdModelChanged) {
			sawFailover = true
		}
	}
	if !sawFailover {
		t.Fatalf("expected typed failover event in %+v", events)
	}
}
