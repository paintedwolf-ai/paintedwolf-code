package guidancedelivery

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	llmtranscript "github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// declaredAnchors lists every local anchor the engine declaration maps or adds.
func declaredAnchors(t *testing.T) []string {
	t.Helper()
	declaration := oar.InstalledEngineDeclaration()
	if declaration == nil {
		t.Fatal("engine declaration unavailable")
	}
	anchors := slices.Collect(maps.Values(declaration.ProfileMap.Core))
	anchors = append(anchors, declaration.HostAnchors...)
	slices.Sort(anchors)
	return slices.Compact(anchors)
}

// For every declared anchor × effect: a queued advisory row keeps the rendered
// guidance as its content, its retention follows the anchor and effect, and
// the model projection carries no policy-feedback part.
func TestQueuedAdvisoryRetentionAndProjection(t *testing.T) {
	svc := frozenFeedbackService(t)
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load guidance codes", err)
	codes := slices.Sorted(maps.Keys(hints.HintCodes))
	if len(codes) == 0 {
		t.Fatal("no registered guidance codes")
	}
	code, ok := policycode.Resolve(codes[0])
	if !ok {
		t.Fatalf("resolve stock code %q", codes[0])
	}
	for _, anchor := range declaredAnchors(t) {
		for _, effect := range oarcore.Effects() {
			sessionID := anchor + "/" + string(effect)
			decision := &oar.Decision{Effect: effect, Code: code, Rule: "rule", Copy: map[string]string{"what": "Advisory copy"}}
			testutil.FailErr(t, sessionID, svc.DeliverAdvisories(t.Context(), sessionID, anchor, decision))
			lease := svc.kicks.LeasePolicyFeedback(sessionID)
			if queued := len(lease.Entries) == 1; queued == oar.InlineAdvisory(anchor, decision.Effect) {
				t.Fatalf("%s: queued = %v, inline = %v", sessionID, queued, oar.InlineAdvisory(anchor, decision.Effect))
			}
			if len(lease.Entries) == 0 {
				continue
			}
			row, err := svc.policyMessage(t.Context(), lease)
			testutil.FailErr(t, sessionID, err)
			var guidanceText, entries []string
			for _, part := range row.ContentParts {
				switch part.Source {
				case api.ContentSourcePolicyGuidance:
					guidanceText = append(guidanceText, part.Content)
				case api.ContentSourcePolicyFeedback:
					entries = append(entries, part.Content)
				default:
					t.Fatalf("%s: undeclared part source %q", sessionID, part.Source)
				}
			}
			if row.Content != strings.Join(guidanceText, "\n\n") || len(entries) != 1 {
				t.Fatalf("%s: content %q holds more than the rendered guidance %q", sessionID, row.Content, guidanceText)
			}

			retained := anchor == oar.AnchorCoordinatorPostTurn && decision.Effect == oarcore.EffectNudge
			history := api.FilterSummaryHistory([]api.Message{
				{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "ask"},
				{ID: "a1", Role: api.MessageRoleAssistant, Content: "reply"},
				row,
				{ID: "u2", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "next"},
			})
			if kept := slices.ContainsFunc(history, func(m api.Message) bool { return m.ID == row.ID }); kept != retained {
				t.Fatalf("%s: retained in a summary of the next turn = %v, want %v", sessionID, kept, retained)
			}

			for _, projected := range llmtranscript.ProjectFor(llmtranscript.AudiencePrivate, []api.Message{row}) {
				if strings.Contains(projected.Content, entries[0]) {
					t.Fatalf("%s: model projection carries the policy-feedback entry:\n%s", sessionID, projected.Content)
				}
			}
		}
	}
}
