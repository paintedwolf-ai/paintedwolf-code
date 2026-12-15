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

func TestWarmTurnAbstentionEmptyOpeningAndLastLoadableRevocation(t *testing.T) {
	t.Run("warm abstention and empty opening still defer late mid-turn speculative suggestions", func(t *testing.T) {
		l := NewLedger()
		all := []string{"command", "edit", "git_diff"}
		l.BeginTurn("s-abs", opening("u1", Boundary{Cache: CacheCold, Reason: ColdFirstTurn}, all...), predict("command"))

		// Warm turn opens with abstention -> speculativeDecisions == 0, yet late suggestion MUST defer!
		l.BeginTurn("s-abs", opening("u2", warm, all...), Decision{Abstained: true})
		applied, deferred := l.AddSpeculative("s-abs", map[string]float64{"git_diff": 0.9})
		if len(applied) != 0 || !slices.Equal(deferred, []string{"git_diff"}) {
			t.Fatalf("warm abstention must still defer late suggestion: applied=%v deferred=%v", applied, deferred)
		}

		// Warm turn opens with empty prediction -> late suggestion MUST still defer!
		l.BeginTurn("s-abs", opening("u3", warm, all...), predict())
		applied2, deferred2 := l.AddSpeculative("s-abs", map[string]float64{"edit": 0.8})
		if len(applied2) != 0 || !slices.Equal(deferred2, []string{"edit"}) {
			t.Fatalf("warm empty opening must still defer late suggestion: applied=%v deferred=%v", applied2, deferred2)
		}
	})

	t.Run("withdrawing last loadable tool keeps empty set authoritative and denies Activate", func(t *testing.T) {
		l := NewLedger()
		l.BeginTurn("s-last", opening("u1", Boundary{Cache: CacheCold, Reason: ColdFirstTurn}, "only_tool"), predict("only_tool"))
		rem := l.Withdraw("s-last", []string{"only_tool"}, WithdrawalPolicyRevocation)
		if !slices.Equal(rem, []string{"only_tool"}) {
			t.Fatalf("expected only_tool withdrawn, got %v", rem)
		}
		// Attempt to resurrect via Activate after loadable map is empty MUST be denied!
		l.Activate("s-last", []string{"only_tool"}, "secret free text need")
		if l.Active("s-last")["only_tool"] || l.Loadable("s-last", "only_tool") {
			t.Fatal("revoking the last loadable tool must keep loadable set authoritatively empty and deny Activate")
		}
		for _, ev := range l.ChangeEvents("s-last") {
			if strings.Contains(ev.Reason, "secret free text") {
				t.Fatalf("free-text need must never be retained in ChangeEvents: %+v", ev)
			}
		}
	})

	t.Run("changeLog is bounded and returned slices cannot alias internal state", func(t *testing.T) {
		l := NewLedger()
		l.BeginTurn("s-bound", opening("u1", Boundary{Cache: CacheCold, Reason: ColdFirstTurn}, "t1", "t2"), predict("t1"))
		for range 80 {
			l.BeginTurn("s-bound", opening("u2", warm, "t1", "t2"), predict("t1"))
			_, _ = l.AddSpeculative("s-bound", map[string]float64{"t2": 0.7})
		}
		events := l.ChangeEvents("s-bound")
		if len(events) > maxStandingChangeEvents {
			t.Fatalf("changeLog grew beyond bound %d: got %d", maxStandingChangeEvents, len(events))
		}
		if len(events) > 0 && len(events[0].Tools) > 0 {
			orig := events[0].Tools[0]
			events[0].Tools[0] = "MUTATED"
			again := l.ChangeEvents("s-bound")
			if again[0].Tools[0] != orig {
				t.Fatalf("ChangeEvents aliased internal Tools slice: got %q, want %q", again[0].Tools[0], orig)
			}
		}
	})

	t.Run("mid-turn FailoverModel promotes still-loadable deferred tools and records typed event", func(t *testing.T) {
		l := NewLedger()
		all := []string{"command", "edit", "web_search", "policy_tool"}
		l.BeginTurn("s-fo", opening("u1", Boundary{Cache: CacheCold, Reason: ColdFirstTurn}, all...), predict("command"))
		l.BeginTurn("s-fo", opening("u2", warm, all...), predict("edit"))

		// Defer two speculative tools mid-turn, then revoke one before failover.
		applied, deferred := l.AddSpeculative("s-fo", map[string]float64{"web_search": 0.9, "policy_tool": 0.8})
		if len(applied) != 0 || !slices.Equal(deferred, []string{"policy_tool", "web_search"}) {
			t.Fatalf("expected both deferred, got applied=%v deferred=%v", applied, deferred)
		}
		_ = l.Withdraw("s-fo", []string{"policy_tool"}, WithdrawalPolicyRevocation)

		promoted := l.FailoverModel("s-fo", "anthropic", "claude-sonnet", "openai", "gpt-5")
		if !slices.Equal(promoted, []string{"web_search"}) {
			t.Fatalf("expected only still-loadable web_search promoted on failover, got %v", promoted)
		}
		if !l.Active("s-fo")["web_search"] || l.Active("s-fo")["policy_tool"] {
			t.Fatalf("unexpected active set after failover: %v", l.Active("s-fo"))
		}
		if len(l.DeferredSpeculative("s-fo")) != 0 {
			t.Fatalf("deferred set should clear on failover, got %v", l.DeferredSpeculative("s-fo"))
		}
		events := l.ChangeEvents("s-fo")
		last := events[len(events)-1]
		if last.Kind != StandingChangeFailover || last.Reason != string(ColdModelChanged) || !slices.Equal(last.Tools, []string{"web_search"}) {
			t.Fatalf("unexpected failover event: %+v", last)
		}
	})

	t.Run("ReconcileCatalog enforces authoritative empty loadable set and records withdrawal", func(t *testing.T) {
		l := NewLedger()
		l.BeginTurn("s-rec", opening("u1", Boundary{Cache: CacheCold, Reason: ColdFirstTurn}, "edit"), predict("edit"))
		if !l.ReconcileCatalog("s-rec", "opening", Surface{}, "") {
			t.Fatal("expected ReconcileCatalog to report removal of edit")
		}
		l.Activate("s-rec", []string{"edit"}, "attempt resurrect")
		if l.Active("s-rec")["edit"] {
			t.Fatal("ReconcileCatalog must keep empty loadable set authoritative and deny Activate")
		}
		if c := l.TurnCounters("s-rec"); c.MandatoryWithdrawals != 1 {
			t.Fatalf("expected 1 mandatory withdrawal from ReconcileCatalog, got %+v", c)
		}
	})
}
