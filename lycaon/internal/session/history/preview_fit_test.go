package history

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type fixedWindowBudgets struct {
	window   int
	output   int
	headroom int
}

func (b fixedWindowBudgets) RequestBudget(_ context.Context, _ string, req modelcall.CompletionRequest) modelcall.RequestBudget {
	return modelcall.RequestBudget{
		Window:        b.window,
		Input:         modelcall.EstimateRequestInput(req),
		Output:        b.output,
		Headroom:      b.headroom,
		MinimumOutput: 128,
	}
}

func TestPreviewFitRequestLeavesCutoffsAndSessionUntouched(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{ProviderID: "mock", Model: "mock"}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	var rows []api.Message
	for i := range 6 {
		rows = append(rows,
			api.Message{ID: fmt.Sprintf("assistant-%d", i), Role: api.MessageRoleAssistant, Content: strings.Repeat("earlier assistant context ", 35)},
			api.Message{ID: fmt.Sprintf("user-%d", i), Role: api.MessageRoleUser, Content: strings.Repeat("earlier user detail ", 35)},
		)
	}
	rows = append(rows, api.Message{
		ID: "current", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser,
		Content:      "Current active request",
		ContentParts: []api.MessageContentPart{{Content: "Current active request", Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser}},
	})
	testutil.FailErr(t, "append transcript", sessionStore.Transcript.AppendMessages(t.Context(), sess.ID, rows...))
	rows, err = sessionStore.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read transcript", err)

	standing := api.Message{ID: "standing", Role: api.MessageRoleSystem, Content: strings.Repeat("Standing frame. ", 30), ContextPinned: true}
	messages := append([]api.Message{standing}, rows...)
	req := modelcall.CompletionRequest{Model: sess.Model, Messages: messages}

	cfg := compaction.DefaultCompactionConfig()
	cfg.ModelContextWindow = 2048
	svc := &Service{
		sessionStore:    sessionStore.Sessions,
		transcriptStore: sessionStore.Transcript,
		compactionStore: sessionStore.Compaction,
		Compactor:       compaction.NewSimpleCompactor(cfg, nil),
		recallAvailable: func(context.Context, *api.Session) bool { return true },
	}

	tightBudgets := fixedWindowBudgets{window: 1200, output: 512, headroom: 128}
	if err := svc.PreviewFitRequest(t.Context(), sess, rows, req, tightBudgets); err != nil {
		t.Fatalf("PreviewFitRequest(tight) = %v, want nil", err)
	}
	view, err := svc.requestView(t.Context(), sess)
	testutil.FailErr(t, "read view", err)
	key := svc.cutoffKey(t.Context(), sess, svc.compactionConfig(t.Context(), sess), view)
	if held, bodies := svc.copyFor(sess.ID).cutoffs.heldFit(key, sess.ID, rows); held != 0 || bodies != 0 {
		t.Fatalf("PreviewFitRequest recorded fit cut: held=%d bodies=%d, want 0/0", held, bodies)
	}
	if facts := svc.cutoffs.takeFacts(sess.ID); !reflect.DeepEqual(facts, modelcall.HistoryCutFacts{}) {
		t.Fatalf("PreviewFitRequest recorded cutoff facts: %+v, want zero", facts)
	}

	impossibleBudgets := fixedWindowBudgets{window: 200, output: 128, headroom: 64}
	var tooSmall *failure.ProviderContextTooSmallError
	if err := svc.PreviewFitRequest(t.Context(), sess, rows, req, impossibleBudgets); !errors.As(err, &tooSmall) {
		t.Fatalf("PreviewFitRequest(impossible) = %v, want ProviderContextTooSmallError", err)
	}
	if held, bodies := svc.copyFor(sess.ID).cutoffs.heldFit(key, sess.ID, rows); held != 0 || bodies != 0 {
		t.Fatalf("failed PreviewFitRequest recorded fit cut: held=%d bodies=%d, want 0/0", held, bodies)
	}

	fitted, err := svc.FitRequest(t.Context(), sess, rows, req, tightBudgets, nil)
	testutil.FailErr(t, "FitRequest(tight)", err)
	if held, _ := svc.copyFor(sess.ID).cutoffs.heldFit(key, sess.ID, rows); held == 0 {
		t.Fatal("FitRequest did not record expected fit cut for tight window")
	}
	if reflect.DeepEqual(fitted.Debug.HistoryCut, modelcall.HistoryCutFacts{}) {
		t.Fatal("FitRequest did not report HistoryCut debug facts")
	}
}
