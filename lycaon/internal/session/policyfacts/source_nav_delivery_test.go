package policyfacts

import (
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	_ "github.com/lycaon/lycaon/internal/repomap/gtsqueries"
	"github.com/lycaon/lycaon/internal/sourcenav"
	guidancetestsetup "github.com/lycaon/lycaon/internal/testsetup/guidance"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestNoteLinkDeliveredRejectsStubsClippedPointersAndOutputMatches(t *testing.T) {
	svc := &Service{}

	pendingNoPtr := sourcenav.PendingNote{
		Note: sourcenav.Note{
			Policy:  sourcenav.PolicyReadContext,
			Summary: "demo.go:5-6 is inside func Outer (lines 3-8).",
		},
	}
	pendingWithPtr := sourcenav.PendingNote{
		Note: sourcenav.Note{
			Policy:  sourcenav.PolicyWriteCalls,
			Summary: "Target has 2 call sites across 2 files; full list: @output/reach/r1.txt",
			Pointer: "@output/reach/r1.txt",
		},
	}

	factsRead := guidance.ToolResultFacts{
		Outcome:  api.ToolResultOutcomeCompleted,
		Codes:    []policycode.Code{policycode.SourceReadContext},
		Rendered: []policycode.Code{policycode.SourceReadContext},
	}
	factsWrite := guidance.ToolResultFacts{
		Outcome:  api.ToolResultOutcomeCompleted,
		Codes:    []policycode.Code{policycode.SourceWriteCalls},
		Rendered: []policycode.Code{policycode.SourceWriteCalls},
	}

	// 1. Replaced overflow/screening stub without original summary must NOT earn dedup credit (even with Pointer == "").
	out := "line 5\nline 6"
	stubDelivered := out + "\n>>> Tool feedback\nAdvisory omitted to stay within budget.\nCode: SOURCE_READ_CONTEXT"
	if svc.noteLinkDelivered(pendingNoPtr, factsRead, out, stubDelivered) {
		t.Fatalf("replaced stub must not earn deduplication credit")
	}

	// 2. Command output containing the exact summary text must NOT earn dedup credit when feedback omitted it.
	spoofOut := pendingNoPtr.Note.Summary
	spoofDelivered := spoofOut + "\n>>> Tool feedback\nAdvisory omitted.\nCode: SOURCE_READ_CONTEXT"
	if svc.noteLinkDelivered(pendingNoPtr, factsRead, spoofOut, spoofDelivered) {
		t.Fatalf("matching command output must not earn deduplication credit")
	}

	// 3. Clipped pointer must NOT earn dedup credit.
	clippedDelivered := out + "\n>>> Tool feedback\nTarget has 2 call sites across 2 files; full list: @output/reach/r1...\nCode: SOURCE_WRITE_CALLS"
	if svc.noteLinkDelivered(pendingWithPtr, factsWrite, out, clippedDelivered) {
		t.Fatalf("clipped pointer must not earn deduplication credit")
	}

	// 4. Authentic delivered note with summary (and pointer when present) earns dedup credit.
	goodRead := out + "\n>>> Tool feedback\n" + pendingNoPtr.Note.Summary + "\nCode: SOURCE_READ_CONTEXT"
	if !svc.noteLinkDelivered(pendingNoPtr, factsRead, out, goodRead) {
		t.Fatalf("expected authentic delivered read note to earn credit")
	}
	goodWrite := out + "\n>>> Tool feedback\n" + pendingWithPtr.Note.Summary + "\nCode: SOURCE_WRITE_CALLS"
	if !svc.noteLinkDelivered(pendingWithPtr, factsWrite, out, goodWrite) {
		t.Fatalf("expected authentic delivered write note with pointer to earn credit")
	}
}

func TestSettleSourceNavigationRetainsVerifiedLinesWhenNoteSuppressed(t *testing.T) {
	guidancetestsetup.Install()
	nav := sourcenav.NewService(nil, nil, nil)
	nav.BeginTurn("s-retain", "t-1")
	svc := &Service{sourceNav: nav}

	goSrc := []byte("package demo\n\nfunc Outer() {\n\ta := 1\n\tb := 2\n\tc := a + b\n\t_ = c\n}\n")
	// First read covers lines 3-4 inside func Outer (lines 3-8) -> missing_boundary note.
	p1, ok := nav.Prepare(t.Context(), sourcenav.EvaluateInput{
		EnabledPolicies: map[string]bool{sourcenav.PolicyReadContext: true, sourcenav.PolicyWriteCalls: true, sourcenav.PolicyAreaContext: true},
		SessionID:       "s-retain",
		TurnID:          "t-1",
		CallerID:        "c1",
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-1",
			Reads: []guidance.SourceNavReadWindow{{
				RootID: "r1", ViewID: "v1", Path: "demo.go", Revision: "rev1",
				FirstLine: 3, LastLine: 4, SourceBytes: goSrc,
			}},
		},
	})
	if !ok || !p1.HasNote() {
		t.Fatalf("expected initial read note")
	}

	// Simulate note replaced by overflow stub while source output itself was NOT replaced.
	facts := guidance.ToolResultFacts{
		Outcome:         api.ToolResultOutcomeCompleted,
		ContentReplaced: false,
		Codes:           []policycode.Code{policycode.SourceReadContext},
		Rendered:        []policycode.Code{policycode.SourceReadContext},
	}
	out := "func Outer() {\n\ta := 1"
	stubDelivered := out + "\n>>> Tool feedback\nAdvisory omitted.\nCode: SOURCE_READ_CONTEXT"
	svc.settleSourceNavigation(p1, facts, out, stubDelivered)

	// Now read lines 5-8: because lines 3-4 WERE retained as delivered, union is 3-8 (full Outer),
	// so no note should fire for Outer!
	p2, ok := nav.Prepare(t.Context(), sourcenav.EvaluateInput{
		EnabledPolicies: map[string]bool{sourcenav.PolicyReadContext: true, sourcenav.PolicyWriteCalls: true, sourcenav.PolicyAreaContext: true},
		SessionID:       "s-retain",
		TurnID:          "t-1",
		CallerID:        "c1",
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-2",
			Reads: []guidance.SourceNavReadWindow{{
				RootID: "r1", ViewID: "v1", Path: "demo.go", Revision: "rev1",
				FirstLine: 5, LastLine: 8, SourceBytes: goSrc,
			}},
		},
	})
	if ok && p2.HasNote() {
		t.Fatalf("expected verified lines 1-4 to be retained independently of suppressed note; got unexpected note %+v", p2.Note)
	}
}
