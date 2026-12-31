package promptloop

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/trainingcapture"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestOverflowRecoveryRequiresReadableSettings(t *testing.T) {
	model := &modelTurn{}
	unread := errors.New("settings unreadable")
	model.Deps.CompactionConfig = func(context.Context, *api.Session) (compaction.CompactionConfig, error) {
		return compaction.CompactionConfig{}, unread
	}
	model.Deps.CompactAfterContextOverflow = func(context.Context, *api.Session, []api.Message, int) ([]api.Message, error) {
		t.Fatal("overflow changed history before reading the project settings")
		return nil, nil
	}
	state := &promptLoopTurnState{history: []api.Message{{ID: "request"}}}
	got, err := model.recoverFromContextOverflow(t.Context(), &api.Session{ID: "s"}, "s", state.history, state, "", "provider", "model", 9000, &failure.ProviderContextTooSmallError{MaxContext: 2048})
	if !errors.Is(err, unread) || got != nil || len(state.history) != 1 || state.history[0].ID != "request" {
		t.Fatalf("overflow recovery returned %v, %v with history %v", got, err, state.history)
	}
}

func TestOverflowRecoveryPreservesCanonicalInstruction(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	opener := api.Message{ID: "request", Ord: 2, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Build and run the game"}
	rows := []api.Message{opener, {ID: "large", Ord: 3, Role: api.MessageRoleAssistant, Content: strings.Repeat("written source ", 3000)}, {ID: "latest", Ord: 4, Role: api.MessageRoleAssistant, Content: "Captured the game"}}
	for _, reloadDropsIntent := range []bool{false, true} {
		model := &modelTurn{}
		if reloadDropsIntent {
			model.Deps.CompactAfterContextOverflow = func(context.Context, *api.Session, []api.Message, int) ([]api.Message, error) { return rows[1:], nil }
		}
		got, err := model.recoverFromContextOverflow(t.Context(), &api.Session{ID: "s"}, "s", rows, nil, "", "provider", "model", 9000, &failure.ProviderContextTooSmallError{MaxContext: 2048})
		testutil.FailErr(t, "recover from context overflow", err)
		found := 0
		for _, row := range got {
			if row.ID == opener.ID {
				found++
				if row.Content != opener.Content || !row.ContextPinned {
					t.Fatalf("instruction changed: %+v", row)
				}
			}
		}
		if found != 1 {
			t.Fatalf("recovery lost or duplicated instruction: %+v", got)
		}
		if rows[0].ContextPinned {
			t.Fatal("recovery mutated canonical history")
		}
	}
}

func TestTheCapturePolicyAsksForTheSurfaceOfThisSessionAndRequest(t *testing.T) {
	var gotSession string
	var gotOffered []string
	reader := testCoordinatorReader(t, "read")
	turn := &modelTurn{Projection: &turnProjection{}, Context: &promptContext{}}
	if policy := turn.trainingCapturePolicy(t.Context(), &api.Session{ID: "s1"}, reader); policy.Surface != nil {
		t.Fatal("a surface hook appeared without a surface dependency")
	}
	turn.Context.Deps.PromptSurface = func(_ context.Context, sess *api.Session, r prompts.Reader, offered []string) (trainingcapture.PromptSurface, error) {
		if !r.Valid() {
			t.Fatal("surface asked without the request reader")
		}
		gotSession, gotOffered = sess.ID, offered
		return trainingcapture.PromptSurface{TurnLoadReceiptID: 3}, nil
	}
	policy := turn.trainingCapturePolicy(t.Context(), &api.Session{ID: "s1"}, reader)
	surface, err := policy.Surface(t.Context(), []string{"read"})
	testutil.FailErr(t, "surface", err)
	if gotSession != "s1" || !slices.Equal(gotOffered, []string{"read"}) || surface.TurnLoadReceiptID != 3 {
		t.Fatalf("surface request = %q %v", gotSession, gotOffered)
	}
	if _, err := turn.trainingCapturePolicy(t.Context(), &api.Session{ID: "s1"}, prompts.Reader{}).Surface(t.Context(), nil); err == nil {
		t.Fatal("an unconstructed request reader reported a surface")
	}
}
