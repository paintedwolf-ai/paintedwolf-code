package promptrender

import (
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

// Every leg notice, with or without a result to report, supplies each fact the
// anchor catalog requires of it.
func TestLegFinishedNoticeSuppliesRequiredFacts(t *testing.T) {
	specs, err := hoststate.AnchorCatalogSpecs()
	if err != nil {
		t.Fatal(err)
	}
	notices := []anchor.LegFinishedFacts{{LegID: "leg-1"}}
	for _, leg := range settledLegs() {
		notices = append(notices, anchor.LegFinishedFacts{LegID: "leg-1", LegStatus: leg.legStatus, NextRound: leg.nextRound, NextRefused: leg.nextRefused})
	}
	required := 0
	for _, v := range specs[anchor.LegFinished.String()].Vars {
		if !v.Required {
			continue
		}
		required++
		for _, facts := range notices {
			if _, ok := facts.Envelope().Vars[v.Name]; !ok {
				t.Errorf("notice %+v omits required fact %s", facts, v.Name)
			}
		}
	}
	if required == 0 {
		t.Fatal("the catalog requires no fact of a finished leg's notice")
	}
}
