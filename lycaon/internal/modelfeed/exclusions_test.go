package modelfeed

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
)

func eligibleChatModel(family string) Model {
	toolCall := true
	return Model{ID: "m", Family: family, ToolCall: &toolCall, Modalities: Modalities{Output: []string{"text"}}}
}

// Every declared family removes an otherwise eligible model, however the feed
// spells its case and surrounding space.
func TestEveryExcludedFamilyIsIneligible(t *testing.T) {
	byFamily, err := LoadFamilyExclusions()
	if err != nil {
		t.Fatalf("load exclusions: %v", err)
	}
	if !ConversationEligible(eligibleChatModel("an-unlisted-family")) {
		t.Fatal("an unlisted family is ineligible")
	}
	for family := range byFamily {
		for _, spelled := range []string{family, strings.ToUpper(family), " " + family + " "} {
			if ConversationEligible(eligibleChatModel(spelled)) {
				t.Errorf("family %q is eligible", spelled)
			}
		}
	}
}

func TestBrokenExclusionsLeaveNoFeedModelEligible(t *testing.T) {
	rule := func(id, families, reason, evidence string) string {
		return "  - id: " + id + "\n    families: [" + families + "]\n    reason: " + reason + "\n    evidence: " + evidence + "\n"
	}
	for label, doc := range map[string]string{
		"missing reason":      "rules:\n" + rule("a", "x", `""`, "e"),
		"missing evidence":    "rules:\n" + rule("a", "x", "r", `""`),
		"no families":         "rules:\n" + rule("a", "", "r", "e"),
		"duplicate id":        "rules:\n" + rule("a", "x", "r", "e") + rule("a", "y", "r", "e"),
		"family in two rules": "rules:\n" + rule("a", "x", "r", "e") + rule("b", "x", "r", "e"),
		"uppercase family":    "rules:\n" + rule("a", "X", "r", "e"),
	} {
		t.Run(label, func(t *testing.T) {
			configtest.Overlay(t, map[config.Rel]string{config.ModelFeedExclusions: doc})
			if _, err := LoadFamilyExclusions(); err == nil {
				t.Fatal("LoadFamilyExclusions accepted the document")
			}
			if ConversationEligible(eligibleChatModel("an-unlisted-family")) {
				t.Fatal("a feed model is eligible while the exclusions cannot be read")
			}
		})
	}
}
