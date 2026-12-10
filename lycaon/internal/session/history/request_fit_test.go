package history

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providers/ollama"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/enumvalues"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func recallToolMeta(t testing.TB) tools.ToolMeta {
	t.Helper()
	return tools.ToolMeta{
		Name:       "recall",
		ArgsSchema: promptstest.ProjectedToolSchemas(t, "recall")["recall"],
	}
}

func recallReachCtx(t testing.TB) context.Context {
	t.Helper()
	return toolreach.WithRequest(t.Context(), promptstest.StockToolReach(t, "recall"))
}

type nativeRequestBudgets struct{ provider *ollama.Provider }

func (b nativeRequestBudgets) RequestBudget(ctx context.Context, _ string, req modelcall.CompletionRequest) modelcall.RequestBudget {
	return b.provider.RequestBudget(ctx, req)
}

func TestCompleteRequestFitsColdOllamaWindowWithoutChangingFrame(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/ps" {
			t.Errorf("budget planning attempted inference: %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"models":[]}`))
	}))
	defer server.Close()
	provider := ollama.New("local", server.URL+"/v1", "", []modelinfo.Entry{{ID: "gemma4:e4b", ContextLength: 16384}})
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{ProviderID: "local", Model: "gemma4:e4b"}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	var rows []api.Message
	for i := 0; i < 8; i++ {
		rows = append(rows, api.Message{ID: fmt.Sprintf("answer-%d", i), Role: api.MessageRoleAssistant, Content: "Ready"},
			api.Message{ID: fmt.Sprintf("feedback-%d", i), Role: api.MessageRoleSystem, Content: strings.Repeat("Recorded feedback. ", 200)})
	}
	rows = append(rows, api.Message{ID: "current", Role: api.MessageRoleUser, Origin: api.MessageOriginUser,
		Authority: api.ContentAuthorityUser, Content: "Recover the original observation",
		ContentParts: []api.MessageContentPart{{Content: "Recover the original observation", Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser}}})
	testutil.FailErr(t, "append canonical history", sessionStore.Transcript.AppendMessages(t.Context(), sess.ID, rows...))
	rows, err = sessionStore.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read canonical history", err)
	standing := api.Message{ID: "standing", Role: api.MessageRoleSystem, Content: strings.Repeat("Standing instructions. ", 850),
		ContextPinned: true, PromptCacheBreakpoint: api.PromptCacheTierStanding}
	volatile := api.Message{ID: "volatile", Role: api.MessageRoleSystem, Content: "Live host state", ContextPinned: true}
	messages := []api.Message{
		standing,
		{ID: "checkpoint", Role: api.MessageRoleUser, CompactionCheckpoint: true, Origin: api.MessageOriginHost},
		{ID: "continuation", Role: api.MessageRoleAssistant, Content: strings.Repeat("Detailed continuation. ", 300),
			ContentParts: []api.MessageContentPart{{Source: "compaction_summary", Content: strings.Repeat("Detailed continuation. ", 300)}}},
	}
	messages = append(messages, rows...)
	messages = append(messages, volatile)
	req := modelcall.CompletionRequest{Model: sess.Model, Messages: messages, Tools: []tools.ToolMeta{
		{Name: "read", ArgsSchema: map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{
			"type": "string", "description": strings.Repeat("Recorded file path. ", 650)}}}},
		recallToolMeta(t),
	}}
	if _, _, err := provider.Prepare(t.Context(), req, true); !errors.Is(err, failure.ErrProviderContextTooSmall) {
		t.Fatalf("fixture must overflow before request fitting: %v", err)
	}
	cfg := compaction.DefaultCompactionConfig()
	cfg.ModelContextWindow = 12288
	history := &Service{sessionStore: sessionStore.Sessions, transcriptStore: sessionStore.Transcript, compactionStore: sessionStore.Compaction, Compactor: compaction.NewSimpleCompactor(cfg, nil), recallAvailable: func(context.Context, *api.Session) bool { return true }}
	fitted, err := history.FitRequest(t.Context(), sess, rows, req, nativeRequestBudgets{provider}, nil)
	testutil.FailErr(t, "fit complete request", err)
	payload, _, err := provider.Prepare(t.Context(), fitted, true)
	testutil.FailErr(t, "prepare fitted native request", err)
	if payload.Options.NumCtx > 16384 || payload.Options.NumPredict <= 0 {
		t.Fatalf("invalid native reservation: %+v", payload.Options)
	}
	if !reflect.DeepEqual(fitted.Messages[0], standing) || !reflect.DeepEqual(fitted.Messages[len(fitted.Messages)-1], volatile) || !reflect.DeepEqual(fitted.Tools, req.Tools) {
		t.Fatal("history fitting changed standing, tools, cache tiers, or live host state")
	}
	current, recovery := 0, false
	for _, row := range fitted.Messages {
		if row.ID == "current" {
			current++
			if row.Content != rows[len(rows)-1].Content || !reflect.DeepEqual(row.ContentParts, rows[len(rows)-1].ContentParts) || row.Authority != api.ContentAuthorityUser {
				t.Fatal("fitting changed the original human instruction")
			}
		}
		recovery = recovery || strings.Contains(row.Content, `recall(history=`)
	}
	if current != 1 || !recovery {
		t.Fatal("fitted request lost the active instruction or canonical recovery")
	}
	canonical, err := sessionStore.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read preserved canonical history", err)
	if !reflect.DeepEqual(canonical, rows) {
		t.Fatal("request fitting changed canonical records")
	}
}

type catalogRequestBudgets struct{ catalog modelcall.Catalog }

func (b catalogRequestBudgets) RequestBudget(ctx context.Context, _ string, req modelcall.CompletionRequest) modelcall.RequestBudget {
	return b.catalog.RequestBudget(ctx, req)
}

func TestRequestFittingKeepsUnchangedHistoryCacheBoundary(t *testing.T) {
	rows := []api.Message{
		{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, ContextPinned: true, Content: "go"},
		{ID: "a1", Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "c1", Name: "read"}}},
		{ID: "t1", Role: api.MessageRoleTool, Content: "result", PromptCacheBreakpoint: api.PromptCacheTierHistory,
			ToolResult: &api.ToolResult{ToolCallID: "c1", Tool: "read", Content: "result"}},
	}
	frame := api.Message{ID: "standing", Role: api.MessageRoleSystem, Content: "Stable instructions", PromptCacheBreakpoint: api.PromptCacheTierStanding}
	req := modelcall.CompletionRequest{Model: "large", Messages: append([]api.Message{frame}, rows...)}
	budgets := catalogRequestBudgets{modelcall.NewCatalog("fixture", []modelinfo.Entry{{ID: "large", ContextLength: 1_000_000}})}
	history := &Service{}
	fitted, err := history.FitRequest(t.Context(), &api.Session{ID: "s", Model: "large"}, rows, req, budgets, nil)
	testutil.FailErr(t, "fit large-window request", err)
	if !reflect.DeepEqual(req, fitted) {
		t.Fatal("an admitted frame changed its cache boundary or history")
	}
}

func TestRequestFittingUsesRemainingOutputAfterHistoryIsMinimal(t *testing.T) {
	provider := ollama.New("local", "http://unused.invalid", "", []modelinfo.Entry{{ID: "small", ContextLength: 16384, MaxTokens: 24576}})
	current := api.Message{ID: "current", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, ContextPinned: true, Content: "Continue"}
	req := modelcall.CompletionRequest{Model: "small", Messages: []api.Message{{ID: "standing", Role: api.MessageRoleSystem}, current}}
	low, high := 1, 70000
	for low < high {
		mid := (low + high) / 2
		req.Messages[0].Content = strings.Repeat("a", mid)
		budget := provider.RequestBudget(t.Context(), req)
		available := budget.Window - budget.Headroom - budget.Input
		if available >= 256 {
			low = mid + 1
			continue
		}
		high = mid
	}
	req.Messages[0].Content = strings.Repeat("a", low)
	budget := provider.RequestBudget(t.Context(), req)
	available := budget.Window - budget.Headroom - budget.Input
	if available < 128 {
		t.Fatalf("fixture skipped usable output allocation: %d", available)
	}
	history := &Service{}
	fitted, err := history.FitRequest(t.Context(), &api.Session{ID: "session", ProviderID: "local", Model: "small"}, []api.Message{current}, req, nativeRequestBudgets{provider}, nil)
	testutil.FailErr(t, "fit minimal history", err)
	if fitted.MaxTokens != available || len(fitted.Messages) != 2 || !reflect.DeepEqual(req.Messages[0], fitted.Messages[0]) || fitted.Messages[1].Content != current.Content {
		t.Fatalf("minimal history fit changed input or output allocation: %d, want %d", fitted.MaxTokens, available)
	}
	req.MaxTokens = 512
	if _, err := history.FitRequest(t.Context(), &api.Session{ID: "session", ProviderID: "local", Model: "small"}, []api.Message{current}, req, nativeRequestBudgets{provider}, nil); !errors.Is(err, failure.ErrProviderContextTooSmall) {
		t.Fatalf("explicit output allocation must remain required: %v", err)
	}
	req.MaxTokens = 0
	req.ThinkingOverride = &modelcall.ThinkingOverride{BudgetTokens: new(1024)}
	if _, err := history.FitRequest(t.Context(), &api.Session{ID: "session", ProviderID: "local", Model: "small"}, []api.Message{current}, req, nativeRequestBudgets{provider}, nil); !errors.Is(err, failure.ErrProviderContextTooSmall) {
		t.Fatalf("human thinking allocation must remain required: %v", err)
	}
}

func TestEveryRequestAdoptsPublishedHistoryProjection(t *testing.T) {
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{ProviderID: "fixture", Model: "large"}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "append original history", sessionStore.Transcript.AppendMessages(t.Context(), sess.ID,
		api.Message{ID: "old", Role: api.MessageRoleAssistant, Content: "Original detail"},
		api.Message{ID: "current", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, ContextPinned: true, Content: "Continue"}))
	canonical, err := sessionStore.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read original history", err)
	summary := api.Message{ID: "summary", Role: api.MessageRoleAssistant, Content: "Recorded continuation",
		ContentParts: []api.MessageContentPart{{Source: "compaction_summary", Content: "Recorded continuation"}}}
	testutil.FailErr(t, "publish projection", sessionStore.Compaction.PutCompactionView(t.Context(), sess.ID, store.CompactionView{
		Generation: 1, CoveredThroughOrd: canonical[0].Ord, CoveredThroughID: canonical[0].ID, SourceSeq: canonical[1].Seq,
		Messages: []api.Message{summary}}))
	history := &Service{sessionStore: sessionStore.Sessions, transcriptStore: sessionStore.Transcript, compactionStore: sessionStore.Compaction}
	budgets := catalogRequestBudgets{modelcall.NewCatalog("fixture", []modelinfo.Entry{{ID: "large", ContextLength: 1_000_000}})}
	for range 2 {
		req := modelcall.CompletionRequest{Model: "large", Messages: canonical}
		fitted, err := history.FitRequest(t.Context(), sess, canonical, req, budgets, nil)
		testutil.FailErr(t, "fit refreshed request", err)
		if len(fitted.Messages) != 2 || fitted.Messages[0].ID != summary.ID || fitted.Messages[1].ID != "current" || sess.CompactionGeneration != 1 {
			t.Fatal("request lost its published continuation after canonical history refresh")
		}
	}
}

func TestActiveToolBodyCanBecomeARecoverableProjection(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"models":[]}`))
	}))
	defer server.Close()
	provider := ollama.New("local", server.URL+"/v1", "", []modelinfo.Entry{{ID: "gemma4:e4b", ContextLength: 16384}})
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{ProviderID: "local", Model: "gemma4:e4b"}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create active session", err)
	args := map[string]any{"path": "observations.txt", "offset": float64(650), "limit": float64(151)}
	body := strings.Repeat("Recorded observation. ", 6000)
	recallBody := strings.Repeat("Recovered page. ", 200)
	testutil.FailErr(t, "append active exchange", sessionStore.Transcript.AppendMessages(t.Context(), sess.ID,
		api.Message{ID: "earlier", Role: api.MessageRoleAssistant, Content: strings.Repeat("Earlier work. ", 120)},
		api.Message{ID: "current", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, ContextPinned: true, Content: "Read the observations"},
		api.Message{ID: "call", Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "read-call", Name: "read", Args: args}}},
		api.Message{ID: "result", Role: api.MessageRoleTool, Content: body, TrustTier: api.ContentTrustTierTrusted,
			ContentParts: []api.MessageContentPart{{Content: body, TrustTier: api.ContentTrustTierUntrusted}},
			ToolResult:   &api.ToolResult{Tool: "read", ToolCallID: "read-call", AssistantMessageID: "call", ToolArgs: args, Content: body, Outcome: api.ToolResultOutcomeCompleted}},
		api.Message{ID: "recall-call", Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "rc-1", Name: "recall"}}},
		api.Message{ID: "recall-result", Role: api.MessageRoleTool, Content: recallBody, TrustTier: api.ContentTrustTierUntrusted,
			ToolResult: &api.ToolResult{Tool: "recall", ToolCallID: "rc-1", AssistantMessageID: "recall-call", Content: recallBody, Outcome: api.ToolResultOutcomeCompleted}}))
	rows, err := sessionStore.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "load active exchange", err)
	standing := api.Message{ID: "standing", Role: api.MessageRoleSystem, ContextPinned: true, Content: strings.Repeat("Standing instructions. ", 1200)}
	req := modelcall.CompletionRequest{Model: sess.Model, Messages: append([]api.Message{standing}, rows...), Tools: []tools.ToolMeta{recallToolMeta(t)}}
	history := &Service{sessionStore: sessionStore.Sessions, transcriptStore: sessionStore.Transcript, compactionStore: sessionStore.Compaction, recallAvailable: func(context.Context, *api.Session) bool { return true }}
	fitted, err := history.FitRequest(t.Context(), sess, rows, req, nativeRequestBudgets{provider}, nil)
	testutil.FailErr(t, "fit active observation", err)
	_, _, err = provider.Prepare(t.Context(), fitted, true)
	testutil.FailErr(t, "prepare projected active observation", err)
	call, result, recallKept := false, false, false
	for _, row := range fitted.Messages {
		if row.ID == "call" {
			call = reflect.DeepEqual(row.ToolCalls, rows[2].ToolCalls)
		}
		if row.ID == "result" {
			result = row.ToolResult != nil && row.ToolResult.ToolCallID == "read-call" && row.ToolResult.AssistantMessageID == "call" && row.ToolResult.Outcome == api.ToolResultOutcomeCompleted && reflect.DeepEqual(row.ToolResult.ToolArgs, args)
			if !strings.Contains(row.Content, `recall(history=`) || row.TrustTier != api.ContentTrustTierUntrusted || row.Authority != api.ContentAuthorityNone {
				t.Fatal("active projection lost recovery or promoted observation trust")
			}
		}
		if row.ID == "recall-result" {
			recallKept = row.Content == recallBody
		}
	}
	if !call || !result || !recallKept {
		t.Fatal("active projection changed call pairing, arguments, outcome, or bounded recall result")
	}
	canonical, err := sessionStore.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "reload original observation", err)
	if !reflect.DeepEqual(rows, canonical) {
		t.Fatal("active projection changed canonical tool records")
	}
}

func TestReviewRecallPageProjectionKeepsCursorContiguous(t *testing.T) {
	body := strings.Repeat("😀", 4096)
	raw, err := json.Marshal(map[string]any{"history": map[string]any{"format": "record", "entries": []any{map[string]any{"message_id": "original", "ord": 1, "content": body, "runes": 9000, "offset": 4096, "seq": 1}}, "next_offset": 8192, "through_ord": 1, "recorded": true}})
	testutil.FailErr(t, "encode record page", err)
	rows := projectRecordedToolBodies(t.Context(), true, []api.Message{{ID: "recall-result", Ord: 3, Role: api.MessageRoleTool, Content: string(raw), ToolResult: &api.ToolResult{Tool: "recall", Content: string(raw)}}})
	var page struct {
		History struct {
			Entries []struct {
				Content string `json:"content"`
				Offset  int    `json:"offset"`
			} `json:"entries"`
			Next int `json:"next_offset"`
		} `json:"history"`
	}
	testutil.FailErr(t, "decode projected page", json.Unmarshal([]byte(rows[0].Content), &page))
	if len(page.History.Entries) == 0 {
		t.Fatalf("projection discarded page entries: %s", rows[0].Content)
	}
	entry := page.History.Entries[0]
	if got := entry.Offset + utf8.RuneCountInString(entry.Content); got != page.History.Next {
		t.Fatalf("projected page has %d Unicode characters and offset %d but next_offset=%d; %d characters are skipped", utf8.RuneCountInString(entry.Content), entry.Offset, page.History.Next, page.History.Next-got)
	}
	indexRaw, err := json.Marshal(map[string]any{"history": map[string]any{"format": "index", "entries": []any{
		map[string]any{"message_id": "m1", "ord": 1, "content": strings.Repeat("a", 800)},
		map[string]any{"message_id": "m2", "ord": 2, "content": strings.Repeat("b", 800)},
		map[string]any{"message_id": "m3", "ord": 3, "content": strings.Repeat("c", 800)},
		map[string]any{"message_id": "m4", "ord": 4, "content": strings.Repeat("d", 15000)},
	}, "through_ord": 4, "recorded": true}})
	testutil.FailErr(t, "encode index page", err)
	indexArgs := map[string]any{"history": map[string]any{"through_ord": 4, "search": "needle"}, "limit": 4}
	indexRows := projectRecordedToolBodies(t.Context(), true, []api.Message{{ID: "recall-index", Ord: 4, Role: api.MessageRoleTool, Content: string(indexRaw), ToolResult: &api.ToolResult{Tool: "recall", Content: string(indexRaw), ToolArgs: indexArgs}}})
	var indexPage struct {
		History     recall.HistoryPage          `json:"history"`
		NextRequest *recall.HistoryContinuation `json:"next_request"`
	}
	testutil.FailErr(t, "decode projected index page", json.Unmarshal([]byte(indexRows[0].Content), &indexPage))
	if len(indexPage.History.Entries) == 0 || indexPage.History.Entries[len(indexPage.History.Entries)-1].Ord != indexPage.History.NextAfterOrd {
		t.Fatalf("projected index page lost contiguous next_after_ord: %+v", indexPage.History)
	}
	if next := indexPage.NextRequest; next == nil || next.History.AfterOrd != indexPage.History.NextAfterOrd || next.History.Search != "needle" || next.Limit != 4 {
		t.Fatalf("projected index lost its complete continuation: %+v", next)
	}
	if _, changed := indexArgs["history"].(map[string]any)["after_ord"]; changed {
		t.Fatal("projection changed the recorded invocation")
	}
}

func TestReviewRequestBudgetCountsAttachedImages(t *testing.T) {
	req := modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Describe the images"}}}
	baseline := modelcall.EstimateRequestInput(req)
	req.Messages[0].ArtifactIDs = []string{"image-1", "image-2", "image-3"}
	got := modelcall.EstimateRequestInput(req)
	want := baseline + 3*providerwire.UnsizedImageTokenEstimate
	if got < want {
		t.Fatalf("budget=%d without images=%d; expected at least %d with 3 attachments", got, baseline, want)
	}
	req.Messages = append(req.Messages,
		api.Message{Role: api.MessageRoleAssistant, ModelReasoning: &api.ModelReasoning{Text: "inspecting", Details: []json.RawMessage{json.RawMessage(`"detail"`)}}},
		api.Message{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Visual: &api.VisualArtifact{Perceive: true}}},
	)
	if withToolVisual := modelcall.EstimateRequestInput(req); withToolVisual < got+providerwire.UnsizedImageTokenEstimate {
		t.Fatalf("budget with perceived tool image = %d, want at least %d", withToolVisual, got+providerwire.UnsizedImageTokenEstimate)
	}
}

func TestReviewFittingHonorsProviderHeadroom(t *testing.T) {
	req := modelcall.CompletionRequest{Model: "small", MaxTokens: 512, Messages: []api.Message{{ID: "standing", Role: api.MessageRoleSystem, Content: strings.Repeat("frame ", 1800)}}}
	budgets := catalogRequestBudgets{modelcall.NewCatalog("fixture", []modelinfo.Entry{{ID: "small", ContextLength: 4096}})}
	svc := &Service{}
	fitted, err := svc.FitRequest(t.Context(), &api.Session{ID: "s", Model: "small"}, nil, req, budgets, nil)
	if err != nil {
		t.Logf("correctly refused required frame: %v", err)
		return
	}
	actual := budgets.RequestBudget(t.Context(), "fixture", fitted)
	if actual.Input+actual.Output+actual.Headroom > actual.Window {
		t.Fatalf("fit admitted input=%d output=%d headroom=%d window=%d, exceeding provider contract by %d", actual.Input, actual.Output, actual.Headroom, actual.Window, actual.Input+actual.Output+actual.Headroom-actual.Window)
	}
}

func TestRequestFittingReservesObservedInputUsage(t *testing.T) {
	current := api.Message{ID: "current", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, ContextPinned: true, Content: strings.Repeat("Measured input. ", 600)}
	rows := []api.Message{current}
	req := modelcall.CompletionRequest{Model: "small", Messages: rows}
	budgets := catalogRequestBudgets{modelcall.NewCatalog("fixture", []modelinfo.Entry{{ID: "small", ContextLength: 8192}})}
	service := &Service{}
	sess := &api.Session{ID: "observed", Model: "small"}
	estimate := compaction.EstimateMessagesTokens(compaction.ContextMessagesFromAPI(rows))
	service.ObserveTokens(sess.ID, sess.ProviderID, sess.Model, estimate*2, estimate)
	fitted, err := service.FitRequest(t.Context(), sess, rows, req, budgets, nil)
	testutil.FailErr(t, "fit observed input usage", err)
	budget := budgets.RequestBudget(t.Context(), "fixture", fitted)
	observed := service.Calibration(t.Context(), sess).ProjectBilled(compaction.EstimateMessagesTokens(compaction.ContextMessagesFromAPI(fitted.Messages)), 0)
	observed += (observed + 9) / 10
	if max(observed, budget.Input)+budget.Output+budget.Headroom > budget.Window {
		t.Fatalf("observed input exceeded fitted window: observed=%d budget=%+v", observed, budget)
	}
	if !reflect.DeepEqual(rows, fitted.Messages) || fitted.MaxTokens <= 0 {
		t.Fatal("output allocation changed the active instruction or was not bounded")
	}
	req.MaxTokens = 4096
	if _, err := service.FitRequest(t.Context(), sess, rows, req, budgets, nil); !errors.Is(err, failure.ErrProviderContextTooSmall) {
		t.Fatalf("explicit output must not overcommit observed input: %v", err)
	}
}

func TestRequestFittingKeepsToolBodyWhenOutputCanYield(t *testing.T) {
	body := strings.Repeat("Recorded observation. ", 1000)
	rows := []api.Message{
		{ID: "intent", Ord: 1, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, ContextPinned: true, Content: "Inspect the observations"},
		{ID: "call", Ord: 2, Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "read-call", Name: "read"}}},
		{ID: "result", Ord: 3, Role: api.MessageRoleTool, Content: body, PromptCacheBreakpoint: api.PromptCacheTierHistory,
			ToolResult: &api.ToolResult{ToolCallID: "read-call", Tool: "read", Content: body}},
	}
	toolDefs := []tools.ToolMeta{{Name: "read", Description: strings.Repeat("Tool schema. ", 800)}}
	req := modelcall.CompletionRequest{Model: "small", Messages: rows, Tools: toolDefs}
	budgets := catalogRequestBudgets{modelcall.NewCatalog("fixture", []modelinfo.Entry{{ID: "small", ContextLength: 16384}})}
	sessionRepositories := storetest.New(t, testdbseed.DefaultProjectID)
	service := &Service{sessionStore: sessionRepositories.Sessions, transcriptStore: sessionRepositories.Transcript, compactionStore: sessionRepositories.Compaction, recallAvailable: func(context.Context, *api.Session) bool { return true }}
	sess := &api.Session{ID: "s", Model: "small"}
	initialTranscript := compaction.EstimateMessagesTokens(compaction.ContextMessagesFromAPI(rows[:1]))
	toolTokens := modelcall.EstimateRequestInput(modelcall.CompletionRequest{Tools: toolDefs})
	service.ObserveTokens(sess.ID, sess.ProviderID, sess.Model, initialTranscript+toolTokens, initialTranscript)
	fitted, err := service.FitRequest(t.Context(), sess, rows, req, budgets, nil)
	testutil.FailErr(t, "allocate output around complete observations", err)
	if !reflect.DeepEqual(rows, fitted.Messages) || fitted.MaxTokens <= 0 {
		t.Fatal("automatic output reservation or tool-schema calibration displaced a tool body that fits")
	}
	budget := budgets.RequestBudget(t.Context(), "fixture", fitted)
	if budget.Input+budget.Output+budget.Headroom > budget.Window {
		t.Fatalf("unprojected observations exceeded fitted window: %+v", budget)
	}
}

func TestRequestFittingDiscardsOtherReceiverCalibration(t *testing.T) {
	rows := []api.Message{{ID: "current", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, ContextPinned: true, Content: "Continue the task"}}
	req := modelcall.CompletionRequest{Model: "small", MaxTokens: 512, Messages: rows}
	budgets := catalogRequestBudgets{modelcall.NewCatalog("fixture", []modelinfo.Entry{{ID: "small", ContextLength: 4096}})}
	for _, receiver := range []struct{ name, providerID, model string }{
		{"provider", "other", "small"}, {"model", "fixture", "large"},
	} {
		t.Run(receiver.name, func(t *testing.T) {
			service := &Service{}
			sess := &api.Session{ID: "switch", ProviderID: receiver.providerID, Model: receiver.model}
			estimate := compaction.EstimateMessagesTokens(compaction.ContextMessagesFromAPI(rows))
			service.ObserveTokens(sess.ID, sess.ProviderID, sess.Model, 100000, estimate)
			if !service.Calibration(t.Context(), sess).Calibrated() {
				t.Fatal("matching receiver lost its observation")
			}
			sess.ProviderID, sess.Model = "fixture", "small"
			if service.Calibration(t.Context(), sess).Calibrated() {
				t.Fatal("receiver switch reused incompatible input usage")
			}
			fitted, err := service.FitRequest(t.Context(), sess, rows, req, budgets, nil)
			testutil.FailErr(t, "fit new receiver without old token ratio", err)
			if !reflect.DeepEqual(fitted.Messages, rows) || fitted.MaxTokens != 512 {
				t.Fatal("receiver switch unnecessarily changed the request")
			}
		})
	}
}

func TestRequestFittingCanProjectRecallBelowSixteenKilobytes(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	raw, err := json.Marshal(map[string]any{"resolution": "matched", "hits": []any{map[string]any{"snippet": strings.Repeat("recorded observation ", 500)}}})
	testutil.FailErr(t, "encode recall observation", err)
	if len(raw) <= 2048 || len(raw) >= 16384 {
		t.Fatal("fixture must exercise the medium recall size")
	}
	rows := []api.Message{
		{ID: "current", Ord: 1, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, ContextPinned: true, Content: "Recover the original observation"},
		{ID: "call", Ord: 2, Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "recall-call", Name: "recall"}}},
		{ID: "result", Ord: 3, Role: api.MessageRoleTool, Content: string(raw), ToolResult: &api.ToolResult{ToolCallID: "recall-call", Tool: "recall", Content: string(raw)}},
	}
	frame := api.Message{ID: "frame", Role: api.MessageRoleSystem, Content: strings.Repeat("standing instruction ", 800)}
	req := modelcall.CompletionRequest{Model: "small", MaxTokens: 512, Messages: append([]api.Message{frame}, rows...), Tools: []tools.ToolMeta{recallToolMeta(t)}}
	budgets := catalogRequestBudgets{modelcall.NewCatalog("fixture", []modelinfo.Entry{{ID: "small", ContextLength: 8192}})}
	sessionRepositories := storetest.New(t, testdbseed.DefaultProjectID)
	service := &Service{sessionStore: sessionRepositories.Sessions, transcriptStore: sessionRepositories.Transcript, compactionStore: sessionRepositories.Compaction, recallAvailable: func(context.Context, *api.Session) bool { return true }}
	fitted, err := service.FitRequest(t.Context(), &api.Session{ID: "s", Model: "small"}, rows, req, budgets, nil)
	testutil.FailErr(t, "fit medium recall around required frame", err)
	budget := budgets.RequestBudget(t.Context(), "fixture", fitted)
	if budget.Input+budget.Output+budget.Headroom > budget.Window {
		t.Fatalf("recall exceeded receiver window: %+v", budget)
	}
	var result string
	for _, row := range fitted.Messages {
		if row.ID == "result" {
			result = row.Content
		}
	}
	if result == "" || result == string(raw) || !strings.Contains(result, "recall(history=") {
		t.Fatal("active recall result lost its bounded canonical recovery")
	}
	if rows[2].Content != string(raw) || rows[2].ToolResult.Content != string(raw) {
		t.Fatal("request fitting changed the recorded observation")
	}
}

func TestRequestProjectionReplaceKeepsTrailingFrameAfterOpenerFirstAndMovedCoverage(t *testing.T) {
	standing := api.Message{ID: "standing", Role: api.MessageRoleSystem, Content: "Standing instructions"}
	chk := api.Message{ID: "chk", Role: api.MessageRoleUser, CompactionCheckpoint: true, Origin: api.MessageOriginHost}
	sum := api.Message{ID: "sum", Role: api.MessageRoleAssistant, Content: "Summary",
		ContentParts: []api.MessageContentPart{{Source: "compaction_summary", Content: "Summary"}}}
	brief := api.Message{ID: "host-source-changes-u2", Role: api.MessageRoleSystem, Origin: api.MessageOriginHost, Content: "Source brief"}
	view := api.Message{ID: "host-view-context-u2", Role: api.MessageRoleSystem, Origin: api.MessageOriginHost, Content: "View context"}
	u2 := api.Message{ID: "u2", Ord: 10, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, ContextPinned: true, Content: "Current turn"}
	a2 := api.Message{ID: "a2", Ord: 40, Role: api.MessageRoleAssistant, Content: "Working reply"}
	execState := api.Message{ID: "exec-state", Role: api.MessageRoleSystem, Origin: api.MessageOriginHost, Content: "<execution_state>"}
	toolProc := api.Message{ID: "tool-proc", Role: api.MessageRoleSystem, Origin: api.MessageOriginHost, Content: "Tool procedure"}

	messages := []api.Message{standing, chk, sum, brief, view, u2, a2, execState, toolProc}
	initialHistory := []api.Message{chk, sum, u2, a2}
	proj := projectRequest(messages, initialHistory)

	notice := api.Message{RequestFrame: api.RequestFrameHistoryCoverage, ID: historyCoverageNoticeID, Role: api.MessageRoleSystem, Origin: api.MessageOriginHost, Content: "Coverage notice"}
	reorderedHistory := []api.Message{u2, chk, sum, notice, a2}
	replaced := proj.replace(reorderedHistory)

	wantIDs := []string{"standing", "host-source-changes-u2", "host-view-context-u2", "u2", "chk", "sum", historyCoverageNoticeID, "a2", "exec-state", "tool-proc"}
	gotIDs := make([]string, 0, len(replaced))
	for _, m := range replaced {
		gotIDs = append(gotIDs, m.ID)
	}
	if !reflect.DeepEqual(gotIDs, wantIDs) {
		t.Fatalf("replaced message order = %v, want %v", gotIDs, wantIDs)
	}
}

func TestFitRequestRecipientAuthorityOverridesCallbackAndBroadContext(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	budgets := catalogRequestBudgets{modelcall.NewCatalog("fixture", []modelinfo.Entry{{ID: "small", ContextLength: 4096}})}

	t.Run("callback true but recall absent from completion request omits recall calls", func(t *testing.T) {
		assertFitRequestCallbackWithoutRecallTool(t, budgets)
	})
	t.Run("broad context reach is overridden by query-only completion request", func(t *testing.T) {
		assertFitRequestBroadContextOverriddenByQueryOnly(t, budgets)
	})
}

func assertFitRequestCallbackWithoutRecallTool(t *testing.T, budgets RequestBudgets) {
	t.Helper()
	repos := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := repos.Sessions.Create(t.Context(), api.CreateSessionRequest{ProviderID: "fixture", Model: "small"}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	var rows []api.Message
	for i := range 10 {
		rows = append(rows,
			api.Message{ID: fmt.Sprintf("a-%d", i), Role: api.MessageRoleAssistant, Content: strings.Repeat("Earlier step detail. ", 80)},
			api.Message{ID: fmt.Sprintf("u-%d", i), Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Next step"},
		)
	}
	rows = append(rows, api.Message{ID: "current", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, ContextPinned: true, Content: "Finish verification"})
	testutil.FailErr(t, "append rows", repos.Transcript.AppendMessages(t.Context(), sess.ID, rows...))
	canonical, err := repos.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "get messages", err)

	cont := &messageview.Continuation{
		Format:            messageview.ContinuationFormat,
		ThroughOrd:        canonical[3].Ord,
		SummaryThroughOrd: canonical[3].Ord,
		Reason:            "summarized",
		Summary:           messageview.ContinuationSummary{Facts: []string{"service port is 8080"}},
		Sources:           []messageview.ContinuationSource{{MessageID: canonical[0].ID, Tool: "read", Handles: []string{"read#3"}}},
	}
	summaryMsg := api.Message{
		ID:           "summary-1",
		Role:         api.MessageRoleAssistant,
		Content:      "placeholder",
		ContentParts: []api.MessageContentPart{{Source: "compaction_summary", Content: "placeholder"}},
	}
	testutil.FailErr(t, "put compaction view", repos.Compaction.PutCompactionView(t.Context(), sess.ID, store.CompactionView{
		Generation:        1,
		CoveredThroughOrd: canonical[3].Ord,
		CoveredThroughID:  canonical[3].ID,
		SourceSeq:         canonical[len(canonical)-1].Seq,
		Continuation:      cont,
		Messages:          []api.Message{summaryMsg},
	}))

	svc := &Service{
		sessionStore:    repos.Sessions,
		transcriptStore: repos.Transcript,
		compactionStore: repos.Compaction,
		recallAvailable: func(context.Context, *api.Session) bool { return true },
	}
	loaded, err := svc.Load(t.Context(), sess)
	testutil.FailErr(t, "load session history", err)
	req := modelcall.CompletionRequest{
		Model:     "small",
		MaxTokens: 256,
		Messages:  append([]api.Message{{ID: "standing", Role: api.MessageRoleSystem, ContextPinned: true, Content: "Standing"}}, loaded...),
		Tools:     []tools.ToolMeta{{Name: "read", ArgsSchema: map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}}}},
	}
	fitted, err := svc.FitRequest(t.Context(), sess, loaded, req, budgets, nil)
	testutil.FailErr(t, "FitRequest without recall tool", err)

	joined := joinMessageContents(fitted.Messages)
	if !strings.Contains(joined, "service port is 8080") || !strings.Contains(joined, "`read#3`") || !strings.Contains(joined, "[host:omitted history ordinals ") {
		t.Fatalf("recipient messages lost summary, source handle, or omission interval:\n%s", joined)
	}
	if strings.Contains(joined, "recall(") {
		t.Fatalf("callback true leaked unoffered recall(...) into recipient messages:\n%s", joined)
	}
}

func assertFitRequestBroadContextOverriddenByQueryOnly(t *testing.T, budgets RequestBudgets) {
	t.Helper()
	repos := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := repos.Sessions.Create(t.Context(), api.CreateSessionRequest{ProviderID: "fixture", Model: "small"}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	var rows []api.Message
	for i := range 10 {
		rows = append(rows,
			api.Message{ID: fmt.Sprintf("qa-%d", i), Role: api.MessageRoleAssistant, Content: strings.Repeat("Earlier observation. ", 80)},
			api.Message{ID: fmt.Sprintf("qu-%d", i), Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Proceed"},
		)
	}
	rows = append(rows, api.Message{ID: "current", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, ContextPinned: true, Content: "Inspect handle"})
	testutil.FailErr(t, "append rows", repos.Transcript.AppendMessages(t.Context(), sess.ID, rows...))
	canonical, err := repos.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "get messages", err)

	cont := &messageview.Continuation{
		Format:            messageview.ContinuationFormat,
		ThroughOrd:        canonical[3].Ord,
		SummaryThroughOrd: canonical[3].Ord,
		Reason:            "summarized",
		Summary:           messageview.ContinuationSummary{Facts: []string{"config loaded"}},
		Sources: []messageview.ContinuationSource{
			{MessageID: canonical[0].ID, Tool: "read", Handles: []string{"read#3"}},
			{MessageID: canonical[2].ID, Tool: "command"},
		},
	}
	summaryMsg := api.Message{
		ID:           "summary-q",
		Role:         api.MessageRoleAssistant,
		Content:      "placeholder",
		ContentParts: []api.MessageContentPart{{Source: "compaction_summary", Content: "placeholder"}},
	}
	testutil.FailErr(t, "put compaction view", repos.Compaction.PutCompactionView(t.Context(), sess.ID, store.CompactionView{
		Generation:        1,
		CoveredThroughOrd: canonical[3].Ord,
		CoveredThroughID:  canonical[3].ID,
		SourceSeq:         canonical[len(canonical)-1].Seq,
		Continuation:      cont,
		Messages:          []api.Message{summaryMsg},
	}))

	svc := &Service{
		sessionStore:    repos.Sessions,
		transcriptStore: repos.Transcript,
		compactionStore: repos.Compaction,
		recallAvailable: func(context.Context, *api.Session) bool { return true },
	}
	broadCtx := recallReachCtx(t)
	queryOnlyRecall := tools.ToolMeta{
		Name: "recall",
		ArgsSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"query": map[string]any{"type": "string"}},
		},
	}
	req := modelcall.CompletionRequest{
		Model:     "small",
		MaxTokens: 256,
		Messages:  append([]api.Message{{ID: "standing", Role: api.MessageRoleSystem, ContextPinned: true, Content: "Standing"}}, canonical...),
		Tools:     []tools.ToolMeta{queryOnlyRecall},
	}
	fitted, err := svc.FitRequest(broadCtx, sess, canonical, req, budgets, nil)
	testutil.FailErr(t, "FitRequest with query-only recall", err)

	joined := joinMessageContents(fitted.Messages)
	if !strings.Contains(joined, `recall(query="handle:read#3")`) {
		t.Fatalf("query-only completion request lost admitted recall(query=...) instruction:\n%s", joined)
	}
	if strings.Contains(joined, "recall(history=") {
		t.Fatalf("broad context reach leaked unprojected recall(history=...) into query-only request:\n%s", joined)
	}
	if !strings.Contains(joined, "[host:omitted history ordinals ") {
		t.Fatalf("query-only completion request lost omitted ordinal range:\n%s", joined)
	}
}

func joinMessageContents(msgs []api.Message) string {
	var b strings.Builder
	for _, m := range msgs {
		b.WriteString(m.Content)
		b.WriteByte('\n')
	}
	return b.String()
}

type artifactAttemptBudget struct{ window int }

func (b artifactAttemptBudget) RequestBudget(_ context.Context, _ string, r modelcall.CompletionRequest) modelcall.RequestBudget {
	return modelcall.RequestBudget{Window: b.window, Input: 800, Output: modelcall.CapOutputTokens(4096, r.MaxTokens, 0), AttemptCeiling: 4096}
}

func TestFittedAgentAttemptYieldsToInputAndHonorsCallerCeiling(t *testing.T) {
	current := api.Message{ID: "u", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Continue", ContextPinned: true}
	sess := &api.Session{ID: "s", ProviderID: "local", Model: "fixture"}
	for _, tc := range []struct{ window, requested, want int }{{16384, 0, 4096}, {16384, 9000, 4096}, {16384, 32, 32}, {1200, 0, 400}} {
		req := modelcall.CompletionRequest{Messages: []api.Message{current}, MaxTokens: tc.requested}
		got, err := (&Service{}).FitRequest(t.Context(), sess, req.Messages, req, artifactAttemptBudget{tc.window}, nil)
		testutil.FailErr(t, "fit qualified attempt", err)
		if got.MaxTokens != tc.want {
			t.Fatalf("window %d, requested %d: got %d, want %d", tc.window, tc.requested, got.MaxTokens, tc.want)
		}
	}
}

func TestFrameRolesSurviveFittingAndStayOffWire(t *testing.T) {
	roles, err := enumvalues.Of[api.RequestFrameRole]()
	testutil.FailErr(t, "enumerate frame roles", err)
	for _, role := range roles {
		row := api.Message{Role: api.MessageRoleSystem, RequestFrame: role}
		ir := compaction.ContextMessageFromAPI(row)
		if got := compaction.ContextMessageToAPI(ir); got.RequestFrame != role {
			t.Fatalf("%s round trip returned %s", role, got.RequestFrame)
		}
		body, err := json.Marshal(row)
		testutil.FailErr(t, "encode message", err)
		var decoded api.Message
		testutil.FailErr(t, "decode message", json.Unmarshal(body, &decoded))
		if decoded.RequestFrame != "" {
			t.Fatalf("%s survived wire encoding", role)
		}
		conversation := api.Message{ID: "conversation", Ord: 1, Role: api.MessageRoleUser}
		for _, id := range []string{"", "frame", conversation.ID, historyCoverageNoticeID} {
			row.ID = id
			projection := projectRequest([]api.Message{row, conversation}, []api.Message{conversation})
			if (len(projection.history) == 2) != role.Properties().ProjectedHistory {
				t.Fatalf("%s with ID %q projected into %v", role, id, projection.history)
			}
			kept, _ := rowsFromCut([]api.Message{row, conversation}, 2)
			if (len(kept) == 0) != role.Properties().HistoryBoundary {
				t.Fatalf("%s with ID %q left %d rows after cut", role, id, len(kept))
			}
		}
	}
}
