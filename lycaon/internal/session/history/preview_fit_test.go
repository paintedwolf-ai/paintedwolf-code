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
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/session/store"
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
		recordsReadable: func(context.Context, *api.Session) bool { return true },
	}

	// Seed a valid newer compaction view (generation 1) and a staged pending enrichment
	// while the caller still holds generation 0.
	covered := rows[3]
	view := store.CompactionView{
		Generation:        1,
		CoveredThroughOrd: covered.Ord,
		CoveredThroughID:  covered.ID,
		SourceSeq:         covered.Seq,
		Messages: []api.Message{
			{ID: "summary-1", Role: api.MessageRoleAssistant, Content: "Earlier summary.", ContentParts: []api.MessageContentPart{{Content: "Earlier summary.", Source: "compaction_summary"}}},
		},
		Continuation: &messageview.Continuation{
			Format:            messageview.ContinuationFormat,
			Window:            cfg.ModelContextWindow,
			ThroughOrd:        covered.Ord,
			SummaryThroughOrd: covered.Ord,
		},
	}
	testutil.FailErr(t, "save newer compaction view", sessionStore.Compaction.PutCompactionView(t.Context(), sess.ID, view))
	staged, err := sessionStore.Compaction.StagePendingCompactionEnrichment(t.Context(), sess.ID, store.PendingCompactionEnrichment{
		SourceGeneration:  1,
		EpisodeID:         "preview-ep",
		ChunkRevision:     1,
		CoveredThroughOrd: covered.Ord,
		CoveredThroughID:  covered.ID,
		SourceSeq:         covered.Seq,
		Messages:          view.Messages,
		Continuation:      view.Continuation,
	})
	testutil.FailErr(t, "stage pending enrichment", err)
	if !staged {
		t.Fatal("failed to stage pending enrichment")
	}

	// Read-only Project on an idle session must not mutate shared cutoffs, caller generation, or pending enrichment.
	if _, err := svc.Project(t.Context(), sess); err != nil {
		t.Fatalf("Project() = %v, want nil", err)
	}
	if sess.CompactionGeneration != 0 {
		t.Fatalf("Project mutated caller generation to %d, want 0", sess.CompactionGeneration)
	}
	if svc.cutoffs.hasSession(sess.ID) {
		t.Fatal("Project mutated shared cutoff tracker state")
	}
	if _, hasPending, err := sessionStore.Compaction.GetPendingCompactionEnrichment(t.Context(), sess.ID); err != nil || !hasPending {
		t.Fatalf("Project consumed pending enrichment: ok=%v err=%v", hasPending, err)
	}

	tightBudgets := fixedWindowBudgets{window: 1200, output: 512, headroom: 128}
	if err := svc.PreviewFitRequest(t.Context(), sess, rows, req, tightBudgets); err != nil {
		t.Fatalf("PreviewFitRequest(tight) = %v, want nil", err)
	}
	key := svc.cutoffKey(t.Context(), sess, requireHistoryBudget(t, svc, sess), svc.requestView(t.Context(), sess))
	if held, bodies := svc.cutoffs.peekHeldFitMark(key, sess.ID, rows); held.ord != 0 || bodies != 0 {
		t.Fatalf("PreviewFitRequest recorded fit cut: held=%d bodies=%d, want 0/0", held.ord, bodies)
	}
	if svc.cutoffs.hasSession(sess.ID) {
		t.Fatal("PreviewFitRequest mutated cutoff tracker state")
	}
	if sess.CompactionGeneration != 0 {
		t.Fatalf("PreviewFitRequest(tight) mutated caller generation to %d, want 0", sess.CompactionGeneration)
	}
	if _, hasPending, err := sessionStore.Compaction.GetPendingCompactionEnrichment(t.Context(), sess.ID); err != nil || !hasPending {
		t.Fatalf("PreviewFitRequest(tight) consumed pending enrichment: ok=%v err=%v", hasPending, err)
	}

	impossibleBudgets := fixedWindowBudgets{window: 200, output: 128, headroom: 64}
	var tooSmall *failure.ProviderContextTooSmallError
	if err := svc.PreviewFitRequest(t.Context(), sess, rows, req, impossibleBudgets); !errors.As(err, &tooSmall) {
		t.Fatalf("PreviewFitRequest(impossible) = %v, want ProviderContextTooSmallError", err)
	}
	if held, bodies := svc.cutoffs.peekHeldFitMark(key, sess.ID, rows); held.ord != 0 || bodies != 0 {
		t.Fatalf("failed PreviewFitRequest recorded fit cut: held=%d bodies=%d, want 0/0", held.ord, bodies)
	}
	if svc.cutoffs.hasSession(sess.ID) || sess.CompactionGeneration != 0 {
		t.Fatalf("failed PreviewFitRequest mutated state: hasSession=%v gen=%d", svc.cutoffs.hasSession(sess.ID), sess.CompactionGeneration)
	}
	if _, hasPending, err := sessionStore.Compaction.GetPendingCompactionEnrichment(t.Context(), sess.ID); err != nil || !hasPending {
		t.Fatalf("failed PreviewFitRequest consumed pending enrichment: ok=%v err=%v", hasPending, err)
	}

	// Real Load + FitRequest adopts the newer view and pending enrichment.
	if _, err := svc.Load(t.Context(), sess); err != nil {
		t.Fatalf("Load() = %v, want nil", err)
	}
	if sess.CompactionGeneration == 0 {
		t.Fatal("Load did not adopt newer compaction generation")
	}
	if _, hasPending, err := sessionStore.Compaction.GetPendingCompactionEnrichment(t.Context(), sess.ID); err != nil || hasPending {
		t.Fatalf("Load did not promote pending enrichment on cold open: ok=%v err=%v", hasPending, err)
	}
	fitted, err := svc.FitRequest(t.Context(), sess, rows, req, tightBudgets, nil)
	testutil.FailErr(t, "FitRequest(tight)", err)
	compCfg, err := svc.compactionConfig(t.Context(), sess)
	testutil.FailErr(t, "compactionConfig", err)
	fitKey := svc.cutoffKey(t.Context(), sess, compCfg, svc.requestView(t.Context(), sess))
	if held, _ := svc.cutoffs.peekHeldFitMark(fitKey, sess.ID, rows); held.ord == 0 {
		t.Fatal("FitRequest did not record expected fit cut for tight window")
	}
	if reflect.DeepEqual(fitted.Debug.HistoryCut, modelcall.HistoryCutFacts{}) {
		t.Fatal("FitRequest did not report HistoryCut debug facts")
	}
}
