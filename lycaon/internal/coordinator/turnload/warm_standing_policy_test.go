package turnload

import (
	"maps"
	"testing"
)

func TestStandingDecisionsAcrossOpenings(t *testing.T) {
	for label, next := range map[string]Decision{"abstain": {Abstained: true}, "empty": {}} {
		t.Run(label, func(t *testing.T) {
			l := NewLedger()
			opening := TurnOpening{OpeningMessageID: "first", Loadable: []string{"alpha", "beta", "gamma"}, Boundary: Boundary{Cache: CacheCold, Reason: ColdFirstTurn}}
			l.BeginTurn("session", opening, Decision{Tools: map[string]float64{"alpha": 0.9}})
			opening.OpeningMessageID = "second"
			opening.Boundary = Boundary{Cache: CacheWarm}
			l.BeginTurn("session", opening, next)
			l.Activate("session", []string{"beta"}, "inspect")
			for range 2 {
				l.ReconcileCatalog("session", opening.OpeningMessageID, opening.Surface(), "")
				if active := l.Active("session"); !maps.Equal(active, map[string]bool{"alpha": true, "beta": true}) {
					t.Fatalf("continuation changed the standing set: %v", active)
				}
			}
			opening.OpeningMessageID = "third"
			l.BeginTurn("session", opening, Decision{Tools: map[string]float64{"gamma": 0.9}})
			if active := l.Active("session"); len(active) != 3 || !active["gamma"] {
				t.Fatalf("warm opening lost tools: %v", active)
			}
			opening.OpeningMessageID = "fourth"
			opening.Boundary = Boundary{Cache: CacheCold, Reason: ColdModelChanged}
			l.BeginTurn("session", opening, Decision{Tools: map[string]float64{"gamma": 0.8}})
			if active := l.Active("session"); !maps.Equal(active, map[string]bool{"beta": true, "gamma": true}) {
				t.Fatalf("cold opening retained predictions or dropped a request: %v", active)
			}
		})
	}
}

func TestWithdrawalCannotRevokeReplacementGrant(t *testing.T) {
	l := NewLedger()
	opening := TurnOpening{OpeningMessageID: "opening", Loadable: []string{"lookup"}, Identities: map[string]string{"lookup": "first"}}
	l.BeginTurn("session", opening, Decision{})
	l.Activate("session", opening.Loadable, "inspect")
	observed := l.Standing("session")
	opening.Identities["lookup"] = "second"
	l.ReconcileCatalog("session", opening.OpeningMessageID, opening.Surface(), "")
	if l.Active("session")["lookup"] {
		t.Fatal("replacement inherited the old grant")
	}
	l.Activate("session", opening.Loadable, "inspect replacement")
	l.Withdraw("session", observed.Tools)
	if !l.Active("session")["lookup"] {
		t.Fatal("stale withdrawal revoked a replacement grant")
	}
}
