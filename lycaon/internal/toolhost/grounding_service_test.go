package toolhost

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/grounding"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

type stubEvidenceLedgerReader struct {
	ledger evidence.Ledger
}

func (r *stubEvidenceLedgerReader) LoadLedger(_ context.Context, _ string) (evidence.Ledger, error) {
	return r.ledger, nil
}

const (
	groundingSession = "session-grounding"
	findingText      = "The handler returns 404."
	seenRef          = "src/handler.go:10"
	unseenRef        = "src/unseen.go:10"
)

func findingAuthor(t *testing.T, sessionID string) tools.ToolContext {
	t.Helper()
	return tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sessionID},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "main", Path: t.TempDir()}}},
	}
}

func handlerWasRead() *stubEvidenceLedgerReader {
	return &stubEvidenceLedgerReader{ledger: evidence.Ledger{
		Handles: map[string]evidence.Record{"read#1": {
			Handle: "read#1", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "src/handler.go",
			Body: []string{"10\tfunc handle() {}"}, LineRanges: []evidence.LineRange{{Start: 10, End: 10}},
		}},
		ByPath: map[string][]string{"src/handler.go": {"read#1"}},
	}}
}

func TestAFindingNeedsAnObservedReferenceInEveryMode(t *testing.T) {
	author := findingAuthor(t, groundingSession)
	for _, mode := range []grounding.Mode{grounding.ModeOff, grounding.ModeWarn, grounding.ModeBlock} {
		svc := &GroundingService{
			Config: grounding.GroundingConfig{Write: grounding.GroundingModeConfig{Mode: mode}},
			Ledger: handlerWasRead(),
		}
		if err := svc.AuditFinding(t.Context(), findingText, seenRef, false, author); err != nil {
			t.Errorf("%s: an observed reference is refused: %v", mode, err)
		}
		err := svc.AuditFinding(t.Context(), findingText, unseenRef, false, author)
		if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.FindingUngrounded || reject.FindingBreakerBlocked {
			t.Errorf("%s: an unseen reference: %v", mode, err)
		}
	}
}

// Two unseen references in a row trip the breaker, which then refuses an
// observed one too. A row that waited and is judged again counts once. Mode off
// counts nothing, and a breaker that only flags refuses nothing.
func TestAFindingCountsTowardTheBreakerOnce(t *testing.T) {
	author := findingAuthor(t, groundingSession)
	refs := []string{unseenRef, seenRef, unseenRef, unseenRef, seenRef}
	const trips = 3
	for _, mode := range []grounding.Mode{grounding.ModeOff, grounding.ModeWarn, grounding.ModeBlock} {
		for _, escalate := range []grounding.EscalateMode{grounding.EscalateFlag, grounding.EscalateBlock} {
			svc := &GroundingService{
				Config: grounding.GroundingConfig{
					Write:          grounding.GroundingModeConfig{Mode: mode},
					CircuitBreaker: grounding.CircuitBreakerConfig{MaxUngroundedWarnings: 9, MaxConsecutiveUngrounded: 2, EscalateMode: escalate},
				},
				State: grounding.NewStateStore(), Ledger: handlerWasRead(),
			}
			blocks := mode != grounding.ModeOff && escalate == grounding.EscalateBlock
			for i, ref := range refs {
				reject := toolrejection.AsToolReject(svc.AuditFinding(t.Context(), findingText, ref, false, author))
				if refused, want := reject != nil, ref == unseenRef || blocks && i > trips; refused != want {
					t.Errorf("%s %s, finding %d: refused = %t, want %t", mode, escalate, i+1, refused, want)
				}
				if blocked := reject != nil && reject.FindingBreakerBlocked; blocked != (blocks && i >= trips) {
					t.Errorf("%s %s, finding %d: blocked by the breaker = %t", mode, escalate, i+1, blocked)
				}
				counted := svc.State.Get(groundingSession)
				_ = svc.AuditFinding(t.Context(), findingText, ref, true, author)
				if again := svc.State.Get(groundingSession); again != counted {
					t.Errorf("%s %s, finding %d counts again after a wait: %+v, then %+v", mode, escalate, i+1, counted, again)
				}
			}
			if counted := svc.State.Get(groundingSession).TotalWarnings > 0; counted == (mode == grounding.ModeOff) {
				t.Errorf("%s: counted = %t", mode, counted)
			}
		}
	}
}

func TestAnObservedFindingEndsOnlyTheStreakOfItsSession(t *testing.T) {
	first, second := findingAuthor(t, "first"), findingAuthor(t, "second")
	svc := &GroundingService{
		Config: grounding.GroundingConfig{
			Write:          grounding.GroundingModeConfig{Mode: grounding.ModeWarn},
			CircuitBreaker: grounding.CircuitBreakerConfig{MaxUngroundedWarnings: 9, MaxConsecutiveUngrounded: 2, EscalateMode: grounding.EscalateBlock},
		},
		State: grounding.NewStateStore(), Ledger: handlerWasRead(),
	}
	_ = svc.AuditFinding(t.Context(), findingText, unseenRef, false, first)
	_ = svc.AuditFinding(t.Context(), findingText, unseenRef, false, second)
	if err := svc.AuditFinding(t.Context(), findingText, seenRef, false, first); err != nil {
		t.Fatalf("an observed reference is refused: %v", err)
	}
	_ = svc.AuditFinding(t.Context(), findingText, unseenRef, false, first)
	_ = svc.AuditFinding(t.Context(), findingText, unseenRef, false, second)
	if svc.State.IsEscalated("first") || !svc.State.IsEscalated("second") {
		t.Fatalf("escalated: first = %t, second = %t", svc.State.IsEscalated("first"), svc.State.IsEscalated("second"))
	}
}
