package guidance_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
)

func TestCloseoutChecksEveryHandleInRangeAndStripsWhole(t *testing.T) {
	t.Parallel()
	fullLedger := evidence.AssembleLedger([]evidence.Record{
		{Handle: "terminal_session#23", Kind: "terminal_session", Shape: evidence.ShapeSurfaceSnapshot},
		{Handle: "terminal_session#32", Kind: "terminal_session", Shape: evidence.ShapeSurfaceSnapshot},
		{Handle: "terminal_session#33", Kind: "terminal_session", Shape: evidence.ShapeSurfaceSnapshot},
		{Handle: "terminal_session#34", Kind: "terminal_session", Shape: evidence.ShapeSurfaceSnapshot},
		{Handle: "terminal_session#35", Kind: "terminal_session", Shape: evidence.ShapeSurfaceSnapshot},
	})
	roots := evidence.CitationRoots{}

	t.Run("all handles observed strip whole range and handle words", func(t *testing.T) {
		t.Parallel()
		src := "Fix the far end at Hanover [terminal_session#32]-[#35] and the call hits the list [terminal_session#23 traceback]."
		draft := guidance.ParseCloseoutDraft(src, guidance.DraftParseOptions(roots, fullLedger))
		if len(draft.Issues) != 0 {
			t.Fatalf("issues = %+v", draft.Issues)
		}
		resolved := guidance.ResolveDraftCitations(roots, "direct", draft, guidance.CloseoutEvidence{Ledger: fullLedger}, nil)
		if rejected := resolved.Rejected(); len(rejected) != 0 {
			t.Fatalf("rejected = %+v", rejected)
		}
		presented := guidance.PresentCloseoutMarkdown(draft, resolved)
		want := "Fix the far end at Hanover and the call hits the list."
		if presented != want {
			t.Fatalf("presented = %q, want %q", presented, want)
		}
	})

	t.Run("missing middle handle in range is rejected", func(t *testing.T) {
		t.Parallel()
		gapLedger := evidence.AssembleLedger([]evidence.Record{
			{Handle: "terminal_session#32", Kind: "terminal_session", Shape: evidence.ShapeSurfaceSnapshot},
			{Handle: "terminal_session#33", Kind: "terminal_session", Shape: evidence.ShapeSurfaceSnapshot},
			{Handle: "terminal_session#35", Kind: "terminal_session", Shape: evidence.ShapeSurfaceSnapshot},
		})
		src := "Fix the far end at Hanover [terminal_session#32]-[#35]."
		draft := guidance.ParseCloseoutDraft(src, guidance.DraftParseOptions(roots, gapLedger))
		if len(draft.Issues) != 0 {
			t.Fatalf("issues = %+v", draft.Issues)
		}
		resolved := guidance.ResolveDraftCitations(roots, "direct", draft, guidance.CloseoutEvidence{Ledger: gapLedger}, nil)
		eval := guidance.EvaluateDraftCitations(draft, resolved)
		if !slices.Equal(eval.UnobservedHandles, []string{"terminal_session#34"}) {
			t.Fatalf("UnobservedHandles = %v, want [terminal_session#34]", eval.UnobservedHandles)
		}
	})

	t.Run("malformed range stays visible as issue", func(t *testing.T) {
		t.Parallel()
		src := "Fix the far end at Hanover [terminal_session#32]-[#bad]."
		draft := guidance.ParseCloseoutDraft(src, guidance.DraftParseOptions(roots, fullLedger))
		if len(draft.Issues) == 0 {
			t.Fatalf("expected parse issue for malformed range, got none")
		}
		resolved := guidance.ResolveDraftCitations(roots, "direct", draft, guidance.CloseoutEvidence{Ledger: fullLedger}, nil)
		if len(resolved.Issues) == 0 {
			t.Fatalf("expected resolved.Issues to carry malformed range")
		}
		presented := guidance.PresentCloseoutMarkdown(draft, resolved)
		if strings.Contains(presented, "#bad") || strings.Contains(presented, "-[") {
			t.Fatalf("presented leaked half-stripped range: %q", presented)
		}
	})
}
