package guard

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/oartest"
)

// Every withheld reason reaches the model as exactly one advisory, and none of
// them can stop a tool.
func TestMidTurnNotePoliciesWarnOnce(t *testing.T) {
	pipeline := oartest.NewCoordinatorGuardPipeline(t)
	if pipeline == nil {
		t.Fatal("stock OAR pipeline unavailable")
	}
	for _, code := range []string{
		policycode.MidTurnNoteUngrounded.String(), policycode.MidTurnNoteHandleUnground.String(), policycode.MidTurnNoteUrlOnlyUnground.String(),
		policycode.MidTurnNoteArtifactUnknown.String(), policycode.MidTurnNoteInvalidSyntax.String(), policycode.MidTurnNoteMarkdownEmbed.String(), policycode.MidTurnNoteWaitFallback.String(), policycode.MidTurnNoteEvidenceUnreadable.String(), policycode.MidTurnNoteImageUnobserved.String(),
		guidance.MidTurnNoteRepairInvalidCode, guidance.MidTurnNoteRepairStaleCode, guidance.MidTurnNoteRepairPublishedCode,
	} {
		t.Run(code, func(t *testing.T) {
			gc := oar.NewGuardContext()
			gc.Session.SessionID = "coordinator"
			gc.Session.MidTurnCitationsRequired = true
			gc.Rejection.RejectObservation = guidance.MidTurnObservation(code)
			gc.PutRejectData(code, guidance.OffenderHintData([]string{"read#9"}))
			res, err := pipeline.EvaluateBlock(context.Background(), oar.AnchorCoordinatorMidTurnNote, gc)
			testutil.FailErr(t, "evaluate", err)
			if res.Decision == nil || res.Decision.Effect != oarcore.EffectWarn {
				t.Fatalf("decision = %+v", res.Decision)
			}
			if res.Decision.Code.String() != code {
				t.Fatalf("decision code = %q, want %q", res.Decision.Code, code)
			}
		})
	}
	t.Run("no observation, no notice", func(t *testing.T) {
		res, err := pipeline.EvaluateBlock(context.Background(), oar.AnchorCoordinatorMidTurnNote, oar.NewGuardContext())
		testutil.FailErr(t, "evaluate", err)
		if res.Decision != nil {
			t.Fatalf("decision = %+v", res.Decision)
		}
	})
}

// A host read failure is not the model's defect, so neither withheld notice may
// send it to fix citations that were never checked.
func TestUnreadableEvidenceCopyNamesNoCitationDefect(t *testing.T) {
	cfg, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load stock policy", err)
	facts := map[string]any{"paintedwolf.mid_turn_evidence_unreadable": true, "paintedwolf.mid_turn_citation_attempted": true, "paintedwolf.mid_turn_citations_required": true}
	for _, code := range []string{policycode.WaitHiddenText.String(), policycode.MidTurnNoteEvidenceUnreadable.String()} {
		entry, ok := cfg.HintCodes[code]
		if !ok {
			t.Fatalf("%s missing from stock policy", code)
		}
		var body strings.Builder
		for _, field := range []string{entry.What, entry.Cause, entry.Why, entry.Fix, entry.Instead} {
			body.WriteString(oarcore.RenderCopy(field, facts) + "\n")
		}
		for _, blame := range []string{"cited nothing", "did not resolve", "citing what it reports"} {
			if strings.Contains(body.String(), blame) {
				t.Errorf("%s blames citations with %q:\n%s", code, blame, body.String())
			}
		}
		if !strings.Contains(body.String(), "could not read the evidence") {
			t.Errorf("%s omits the read failure:\n%s", code, body.String())
		}
	}
}

// Withheld mid-turn note copy states that tools in the response already ran so
// the model continues from their results rather than re-running completed calls.
func TestWithheldMidTurnNoteCopyStatesToolsAlreadyRan(t *testing.T) {
	cfg, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load stock policy", err)
	facts := map[string]any{
		"paintedwolf.mid_turn_citations_required": true,
		"paintedwolf.observed_handles_sample":     "task#1",
		"paintedwolf.offender_sample":             "bad#1",
	}
	for _, code := range []string{
		policycode.MidTurnNoteUngrounded.String(),
		policycode.MidTurnNoteHandleUnground.String(),
		policycode.MidTurnNoteUrlOnlyUnground.String(),
		policycode.MidTurnNoteArtifactUnknown.String(),
		policycode.MidTurnNoteInvalidSyntax.String(),
		policycode.MidTurnNoteMarkdownEmbed.String(),
		policycode.MidTurnNoteImageUnobserved.String(),
		policycode.MidTurnNoteEvidenceUnreadable.String(),
	} {
		entry, ok := cfg.HintCodes[code]
		if !ok {
			t.Fatalf("%s missing from stock policy", code)
		}
		var body strings.Builder
		for _, field := range []string{entry.What, entry.Cause, entry.Why, entry.Fix, entry.Instead} {
			body.WriteString(oarcore.RenderCopy(field, facts) + "\n")
		}
		rendered := body.String()
		if !strings.Contains(rendered, "already ran") || !strings.Contains(rendered, "do not re-run") {
			t.Errorf("%s omits completed-tool guidance:\n%s", code, rendered)
		}
	}
}
