package history

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/requestframe"
)

const rewordedContinuationTemplate = `{% if level == "references" %}{% if omitted_through_ord %}Gap {{ omitted_from_ord }}..{{ omitted_through_ord }} unsummarized.{% elif through_ord %}Covered <= {{ through_ord }}.{% else %}Prior context omitted.{% endif %}
{% if session_records and through_ord %}Page ` + "`" + `sqlite3 -readonly {{ session_records }} "SELECT ord FROM messages WHERE ord <= {{ through_ord }}"` + "`" + `{% else %}Re-read live sources.{% endif %}{% else %}Summary through {{ through_ord }}
{% for s in compacted_sources %}{% for h in s.handles %}{{ h }}{% endfor %}{% endfor %}{% endif %}`

// Keep callers serial until cleanup restores process-wide guidance.
func installRewordedContinuationRenderer(t *testing.T) {
	t.Helper()
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	testutil.FailErr(t, "register reworded continuation template", engine.Register("guidance/compaction/continuation-record.md", rewordedContinuationTemplate))
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(engine))
	t.Cleanup(func() { guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t)) })
}

func TestRequestRestoresInstructionMissingFromAssembledMessages(t *testing.T) {
	opener := api.Message{ID: "request", Ord: 2, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Build a game"}
	capture := api.Message{ID: "capture", Ord: 11, Role: api.MessageRoleTool}
	history := []api.Message{opener, capture}
	req := modelcall.CompletionRequest{Messages: []api.Message{{ID: "system", Role: api.MessageRoleSystem}, capture, {ID: "procedure", Role: api.MessageRoleSystem}}}
	_, restored, err := prepareRequestHistory(t.Context(), nil, &api.Session{}, history, req)
	testutil.FailErr(t, "restore active request", err)
	if len(restored.Messages) != 4 || restored.Messages[1].ID != opener.ID || !restored.Messages[1].ContextPinned {
		t.Fatalf("active request not restored in history slot: %+v", restored.Messages)
	}
	testutil.FailErr(t, "validate restored request", validateRequestIntent(history, restored.Messages))
	if err := validateRequestIntent(history, req.Messages); err == nil {
		t.Fatal("missing request passed validation")
	}
	if history[0].ContextPinned {
		t.Fatal("request preparation mutated canonical history")
	}
}

func TestRequestIntentSurvivesViewReplacementWithoutDuplication(t *testing.T) {
	opener := api.Message{ID: "request", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Run it in a container"}
	source := []api.Message{opener}
	rows := []api.Message{{ID: "summary", Role: api.MessageRoleAssistant}, opener}
	for range 3 {
		rows = messageview.PreserveRequestIntent(rows, source)
	}
	if len(rows) != 2 || !rows[1].ContextPinned {
		t.Fatalf("repeated projection = %+v", rows)
	}
	if got := messageview.PreserveRequestIntent(nil, source); len(got) != 1 || got[0].Content != opener.Content {
		t.Fatalf("empty projection = %+v", got)
	}
	if got := messageview.PreserveRequestIntent(rows, nil); len(got) != 2 {
		t.Fatal("missing source changed history")
	}
	testutil.FailErr(t, "validate host-only request", validateRequestIntent(nil, nil))
}

func TestRestoredRequestNamesOmittedHistory(t *testing.T) {
	opener := api.Message{ID: "request", Ord: 2, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Build a game"}
	middle := api.Message{ID: "earlier", Ord: 3, Role: api.MessageRoleAssistant, Content: "Earlier work"}
	latest := api.Message{ID: "latest", Ord: 4, Role: api.MessageRoleAssistant, Content: "Recent work"}
	source := []api.Message{opener, middle, latest}
	req := modelcall.CompletionRequest{Messages: []api.Message{latest}}
	_, restored, err := prepareRequestHistory(t.Context(), nil, &api.Session{}, source, req)
	testutil.FailErr(t, "restore request and omission", err)
	if len(restored.Messages) != 3 || restored.Messages[0].ID != opener.ID || restored.Messages[1].ID != historyCoverageNoticeID || restored.Messages[2].ID != latest.ID {
		t.Fatalf("restored history = %+v", restored.Messages)
	}
	want, err := omissionNotice(t.Context(), historyCoverageNoticeID, 3, 3, nil)
	testutil.FailErr(t, "render missing interval", err)
	if restored.Messages[1].Content != want.Content {
		t.Fatal("omission did not identify missing history")
	}
	_, again, err := prepareRequestHistory(t.Context(), nil, &api.Session{}, source, restored)
	testutil.FailErr(t, "prepare restored request again", err)
	if countID(again.Messages, historyCoverageNoticeID) != 1 {
		t.Fatal("repeated preparation duplicated omission")
	}
}

// A request leaves out stored rows it carries in another form. Only a cut that
// removes something the model would have read is an omission.
func TestOnlyCutHistoryIsNamedAsOmitted(t *testing.T) {
	source := []api.Message{
		{ID: "request", Ord: 1, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Build a game"},
		{ID: "withdrawn", Ord: 2, Role: api.MessageRoleAssistant, Kind: api.MessageKindDraft, DraftStatus: api.DraftStatusWithdrawn, Content: "First attempt"},
		{ID: "carrier", Ord: 3, Role: api.MessageRoleAssistant, Content: "Writing it now.", ToolCalls: []api.ToolCall{{ID: "call", Name: "command"}}},
		{ID: api.MidTurnNoteID("carrier"), Ord: 4, Role: api.MessageRoleAssistant, Kind: api.MessageKindAgentNote, NoteCarrierID: "carrier", Content: "Writing it now."},
		{ID: "result", Ord: 5, Role: api.MessageRoleTool, Content: "written", ToolResult: &api.ToolResult{ToolCallID: "call", Tool: "command", AssistantMessageID: "carrier", Content: "written"}},
		{ID: "kick", Ord: 6, Role: api.MessageRoleUser, Origin: api.MessageOriginHost, Visibility: api.MessageVisibilityInternal, Kind: api.MessageKindHostKick, HostSignalID: "worker.task.finished", Content: "Read the report.",
			ContentParts: []api.MessageContentPart{{Source: api.ContentSourceKickInstruction, Content: "Read the report."}}},
		{ID: "latest", Ord: 7, Role: api.MessageRoleAssistant, Content: "The game is ready."},
	}
	sent := api.FilterProviderPromptHistory(source)
	budgets := catalogRequestBudgets{modelcall.NewCatalog("fixture", []modelinfo.Entry{{ID: "large", ContextLength: 196608}})}
	fit := func(rows []api.Message) ([]modelcall.HistoryOmissionInterval, int) {
		t.Helper()
		fitted, err := (&Service{}).FitRequest(t.Context(), &api.Session{ID: "s-unsent", Model: "large"}, source, modelcall.CompletionRequest{Model: "large", Messages: rows}, budgets, nil)
		testutil.FailErr(t, "fit request", err)
		notices := 0
		for _, row := range fitted.Messages {
			if messageview.IsHistoryCoverageNotice(row) {
				notices++
			}
		}
		return fitted.Debug.HistoryCut.Omissions, notices
	}
	if omissions, notices := fit(sent); len(sent) != 4 || len(omissions) != 0 || notices != 0 {
		t.Fatalf("uncut request of %d rows named %v with %d notices", len(sent), omissions, notices)
	}
	cut := []api.Message{source[0], source[6]}
	if omissions, notices := fit(cut); notices != 1 || len(omissions) != 1 || omissions[0] != (modelcall.HistoryOmissionInterval{From: 2, Through: 6}) {
		t.Fatalf("cut request named %v with %d notices, want one interval 2..6", omissions, notices)
	}
}

func TestRestoredRequestNamesDisjointOmittedRangesAroundKeptRow(t *testing.T) {
	opener := api.Message{ID: "request", Ord: 2, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Build a game"}
	omittedLeft := api.Message{ID: "omitted-left", Ord: 3, Role: api.MessageRoleAssistant, Content: "Left omitted work"}
	keptMiddle := api.Message{ID: "kept-middle", Ord: 4, Role: api.MessageRoleAssistant, Content: "Kept middle work"}
	omittedRight := api.Message{ID: "omitted-right", Ord: 5, Role: api.MessageRoleAssistant, Content: "Right omitted work"}
	latest := api.Message{ID: "latest", Ord: 6, Role: api.MessageRoleAssistant, Content: "Recent work"}
	source := []api.Message{opener, omittedLeft, keptMiddle, omittedRight, latest}
	req := modelcall.CompletionRequest{Messages: []api.Message{keptMiddle, latest}}

	_, restored, err := prepareRequestHistory(t.Context(), nil, &api.Session{}, source, req)
	testutil.FailErr(t, "restore request with omissions on both sides of kept row", err)

	if len(restored.Messages) != 5 {
		t.Fatalf("restored length = %d, want 5 ([opener, notice 3..3, kept 4, notice 5..5, latest 6]): %+v", len(restored.Messages), restored.Messages)
	}
	if restored.Messages[0].ID != opener.ID || restored.Messages[2].ID != keptMiddle.ID || restored.Messages[4].ID != latest.ID {
		t.Fatalf("unexpected non-notice message order: %+v", restored.Messages)
	}
	if restored.Messages[1].HostSignalID != formatOmissionSignal(3, 3) {
		t.Fatalf("left omission signal = %q, want %q", restored.Messages[1].HostSignalID, formatOmissionSignal(3, 3))
	}
	if restored.Messages[3].HostSignalID != formatOmissionSignal(5, 5) {
		t.Fatalf("right omission signal = %q, want %q", restored.Messages[3].HostSignalID, formatOmissionSignal(5, 5))
	}
}

func TestFitRequestSplitsExistingOmissionNoticeAroundRetainedOrdinal(t *testing.T) {
	opener := api.Message{ID: "request", Ord: 2, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Build a game"}
	omittedLeft := api.Message{ID: "omitted-left", Ord: 3, Role: api.MessageRoleAssistant, Content: "Left omitted work"}
	keptMiddle := api.Message{ID: "kept-middle", Ord: 4, Role: api.MessageRoleAssistant, Content: "Kept middle work"}
	omittedRight := api.Message{ID: "omitted-right", Ord: 5, Role: api.MessageRoleAssistant, Content: "Right omitted work"}
	latest := api.Message{ID: "latest", Ord: 6, Role: api.MessageRoleAssistant, Content: "Recent work"}
	source := []api.Message{opener, omittedLeft, keptMiddle, omittedRight, latest}

	existingNotice, err := omissionNotice(t.Context(), historyCoverageNoticeID, 3, 5, nil)
	testutil.FailErr(t, "build existing omission notice 3..5", err)

	budgets := catalogRequestBudgets{modelcall.NewCatalog("fixture", []modelinfo.Entry{{ID: "large", ContextLength: 196608}})}
	svc := &Service{}
	req := modelcall.CompletionRequest{
		Model:    "large",
		Messages: []api.Message{opener, *existingNotice, keptMiddle, latest},
	}

	fitted, err := svc.FitRequest(t.Context(), &api.Session{ID: "s-split", Model: "large"}, source, req, budgets, nil)
	testutil.FailErr(t, "FitRequest with existing notice spanning retained ordinal", err)

	if len(fitted.Messages) != 5 {
		t.Fatalf("fitted length = %d, want 5 ([opener, notice 3..3, kept 4, notice 5..5, latest 6]): %+v", len(fitted.Messages), fitted.Messages)
	}
	if fitted.Messages[0].ID != opener.ID || fitted.Messages[2].ID != keptMiddle.ID || fitted.Messages[4].ID != latest.ID {
		t.Fatalf("unexpected non-notice message order: %+v", fitted.Messages)
	}
	if fitted.Messages[1].HostSignalID != formatOmissionSignal(3, 3) {
		t.Fatalf("left omission signal = %q, want %q", fitted.Messages[1].HostSignalID, formatOmissionSignal(3, 3))
	}
	if fitted.Messages[3].HostSignalID != formatOmissionSignal(5, 5) {
		t.Fatalf("right omission signal = %q, want %q", fitted.Messages[3].HostSignalID, formatOmissionSignal(5, 5))
	}
	if fitted.Provenance == nil {
		t.Fatal("expected provenance omissions on fitted request")
	}
	wantIntervals := []modelcall.HistoryOmissionInterval{{From: 3, Through: 3}, {From: 5, Through: 5}}
	if len(fitted.Provenance.Omissions) != len(wantIntervals) ||
		fitted.Provenance.Omissions[0] != wantIntervals[0] ||
		fitted.Provenance.Omissions[1] != wantIntervals[1] {
		t.Fatalf("provenance omissions = %+v, want %+v", fitted.Provenance.Omissions, wantIntervals)
	}
}

func TestFitRequestRewordedOmissionNoticeNarrowsRecipientWithoutEnglishParsing(t *testing.T) {
	cfg := compaction.DefaultCompactionConfig()
	svc, sqlStore, sess := newTurnSession(t, cfg)
	svc.SetCompactor(nil)
	installRewordedContinuationRenderer(t)
	svc.recordsReadable = func(context.Context, *api.Session) bool { return true }
	canonical := seedTurn(t, sqlStore, sess.ID, 300, "recorded observation")

	cont := &messageview.Continuation{
		Format:            messageview.ContinuationFormat,
		ThroughOrd:        40,
		SummaryThroughOrd: 20,
		Reason:            "summarized",
		Summary:           messageview.ContinuationSummary{Facts: []messageview.ContinuationSummaryItem{{Text: "inventory indexed", StartOrd: 1, EndOrd: 20}}},
		Sources:           []messageview.ContinuationSource{{MessageID: canonical[2].ID, Tool: "read", Handles: []string{"read#2"}}},
	}
	summaryMsg := api.Message{
		ID:           "summary",
		Role:         api.MessageRoleAssistant,
		Content:      "placeholder",
		ContentParts: []api.MessageContentPart{{Source: "compaction_summary", Content: "placeholder"}},
	}
	testutil.FailErr(t, "put view", sqlStore.Compaction.PutCompactionView(t.Context(), sess.ID, store.CompactionView{
		Generation:        1,
		CoveredThroughOrd: 40,
		CoveredThroughID:  canonical[39].ID,
		SourceSeq:         canonical[len(canonical)-1].Seq,
		Continuation:      cont,
		Messages:          []api.Message{summaryMsg},
	}))

	broadCtx := recordsReachCtx(t)
	loaded, err := svc.Load(broadCtx, sess)
	testutil.FailErr(t, "load under broad context", err)
	noticeIdx := indexOfID(loaded, historyCoverageNoticeID)
	if noticeIdx < 0 {
		t.Fatal("expected tail omission notice in loaded history")
	}
	var wantThrough int64
	for _, after := range loaded[noticeIdx+1:] {
		if after.Ord > 40 {
			wantThrough = after.Ord - 1
			break
		}
	}
	wantSignal := formatOmissionSignal(41, wantThrough)
	if loaded[noticeIdx].HostSignalID != wantSignal {
		t.Fatalf("HostSignalID = %q, want %q", loaded[noticeIdx].HostSignalID, wantSignal)
	}
	wantGap := fmt.Sprintf("Gap 41..%d unsummarized.", wantThrough)
	if !strings.Contains(loaded[noticeIdx].Content, wantGap) || !strings.Contains(loaded[noticeIdx].Content, recordQuery) {
		t.Fatalf("broad loaded notice did not render its gap and query:\n%s", loaded[noticeIdx].Content)
	}

	budgets := catalogRequestBudgets{modelcall.NewCatalog("fixture", []modelinfo.Entry{{ID: sess.Model, ContextLength: 196608}})}
	standing := api.Message{ID: "standing", Role: api.MessageRoleSystem, ContextPinned: true, Content: "Standing"}

	withoutCommand := modelcall.CompletionRequest{
		Model:    sess.Model,
		Messages: append([]api.Message{standing}, loaded...),
		Tools:    []tools.ToolMeta{{Name: "read", ArgsSchema: map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}}}},
	}
	fittedWithoutCommand, err := svc.FitRequest(broadCtx, sess, loaded, withoutCommand, budgets, nil)
	testutil.FailErr(t, "FitRequest for a reader without command", err)
	gotNotice := fittedWithoutCommand.Messages[indexOfID(fittedWithoutCommand.Messages, historyCoverageNoticeID)].Content
	if !strings.Contains(gotNotice, wantGap) {
		t.Fatalf("reworded notice lost exact interval for a reader without command:\n%s", gotNotice)
	}
	if joined := joinMessageContents(fittedWithoutCommand.Messages); strings.Contains(joined, "sqlite3") || strings.Contains(joined, "recall(") {
		t.Fatalf("the turn's records query leaked into a request without command:\n%s", joined)
	}
}

func TestFitRequestRecoversOmissionIntervalFromCoordinatesAndFallsBackSafely(t *testing.T) {
	budgets := catalogRequestBudgets{modelcall.NewCatalog("fixture", []modelinfo.Entry{{ID: "large", ContextLength: 196608}})}

	t.Run("recovers interval from structured history coordinates when HostSignalID is unset", func(t *testing.T) {
		assertCoordinateOmissionRecovery(t, budgets, false)
	})
	t.Run("rewound middle", func(t *testing.T) {
		assertCoordinateOmissionRecovery(t, budgets, true)
	})
	t.Run("unrecoverable interval renders safe factual coverage without stale callable guidance", func(t *testing.T) {
		assertUnrecoverableOmissionFallback(t, budgets)
	})
}

func assertCoordinateOmissionRecovery(t *testing.T, budgets RequestBudgets, sparse bool) {
	t.Helper()
	installRewordedContinuationRenderer(t)
	repos := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := repos.Sessions.Create(t.Context(), api.CreateSessionRequest{ProviderID: "fixture", Model: "large"}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	rows := []api.Message{{ID: "opener", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Implement feature"}}
	for i := 2; i <= 14; i++ {
		rows = append(rows, api.Message{ID: fmt.Sprintf("m-%d", i), Role: api.MessageRoleAssistant, Content: fmt.Sprintf("obs %d", i)})
	}
	if sparse {
		rows[6].Role, rows[6].Origin = api.MessageRoleUser, api.MessageOriginUser
		testutil.FailErr(t, "append before rewind", repos.Transcript.AppendMessages(t.Context(), sess.ID, rows[:10]...))
		storetest.Rewind(t, repos.Rewind, sess.ID, rows[6].ID)
		rows = rows[10:]
	}
	testutil.FailErr(t, "append rows", repos.Transcript.AppendMessages(t.Context(), sess.ID, rows...))
	canonical, err := repos.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "get messages", err)

	testutil.FailErr(t, "put view", repos.Compaction.PutCompactionView(t.Context(), sess.ID, store.CompactionView{
		Generation:        1,
		CoveredThroughOrd: 4,
		CoveredThroughID:  canonical[3].ID,
		SourceSeq:         canonical[len(canonical)-1].Seq,
		Messages: []api.Message{{
			ID:           "sum",
			Role:         api.MessageRoleAssistant,
			Content:      "Summary",
			ContentParts: []api.MessageContentPart{{Source: "compaction_summary", Content: "Summary"}},
		}},
	}))

	staleNotice := api.Message{
		ID:              historyCoverageNoticeID,
		Role:            api.MessageRoleSystem,
		Origin:          api.MessageOriginHost,
		Authority:       api.ContentAuthoritySystem,
		TrustTier:       api.ContentTrustTierTrusted,
		ContextPinned:   true,
		RequestAssembly: requestframe.State{Role: requestframe.HistoryCoverage, ModelProjected: true},
		ContentParts: []api.MessageContentPart{{
			Source:    api.ContentSourceAuthorityNotice,
			Content:   "Authority header",
			Origin:    api.MessageOriginHost,
			Authority: api.ContentAuthoritySystem,
			TrustTier: api.ContentTrustTierTrusted,
		}},
		Content: "Authority header\n\nCustom wording without ordinals.\nPage `recall(history={\"after_ord\":0,\"through_ord\":12})`",
	}
	assembled := []api.Message{staleNotice, canonical[0], canonical[len(canonical)-2], canonical[len(canonical)-1]}
	svc := &Service{
		sessionStore:    repos.Sessions,
		transcriptStore: repos.Transcript,
		compactionStore: repos.Compaction,
		recordsReadable: func(context.Context, *api.Session) bool { return true },
	}
	req := modelcall.CompletionRequest{
		Model:    "large",
		Messages: assembled,
		Tools:    []tools.ToolMeta{{Name: "read", ArgsSchema: map[string]any{"type": "object"}}},
	}
	fitted, err := svc.FitRequest(t.Context(), sess, assembled, req, budgets, nil)
	testutil.FailErr(t, "FitRequest coordinate recovery", err)
	want := []modelcall.HistoryOmissionInterval{{From: 5, Through: 12}}
	if sparse {
		want = []modelcall.HistoryOmissionInterval{{From: 5, Through: 6}, {From: 11, Through: 12}}
	}
	got := snapshotCoverageNotices(fitted.Messages)
	if len(got) != len(want) {
		t.Fatalf("coverage %v, want %v", got, want)
	}
	for i, notice := range got {
		if notice.From != want[i].From || notice.Through != want[i].Through {
			t.Errorf("coverage %v, want %v", got, want)
		}
	}
	headers := 0
	for _, row := range fitted.Messages {
		for _, part := range row.ContentParts {
			if part.Source == api.ContentSourceAuthorityNotice {
				headers++
			}
		}
	}
	if headers != 1 {
		t.Fatalf("got %d authority notices", headers)
	}
}

func assertUnrecoverableOmissionFallback(t *testing.T, budgets RequestBudgets) {
	t.Helper()
	staleNotice := api.Message{
		RequestAssembly: requestframe.State{Role: requestframe.HistoryCoverage}, ID: historyCoverageNoticeID,
		Role:          api.MessageRoleSystem,
		Origin:        api.MessageOriginHost,
		Authority:     api.ContentAuthoritySystem,
		TrustTier:     api.ContentTrustTierTrusted,
		ContextPinned: true,
		Content:       "Unparseable notice text with `recall(history={\"after_ord\":0,\"through_ord\":99})`",
	}
	unnumbered := []api.Message{
		{ID: "u-unnumbered", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Continue"},
		staleNotice,
		{ID: "a-unnumbered", Role: api.MessageRoleAssistant, Content: "Working"},
	}
	svc := &Service{recordsReadable: func(context.Context, *api.Session) bool { return true }}
	req := modelcall.CompletionRequest{
		Model:    "large",
		Messages: unnumbered,
		Tools:    []tools.ToolMeta{commandToolMeta(t)},
	}
	fitted, err := svc.FitRequest(t.Context(), &api.Session{ID: "s", Model: "large"}, unnumbered, req, budgets, nil)
	testutil.FailErr(t, "FitRequest unrecoverable fallback", err)
	gotNotice := fitted.Messages[indexOfID(fitted.Messages, historyCoverageNoticeID)].Content
	if !strings.Contains(gotNotice, "[host:earlier history omitted; no summary covers it]") {
		t.Fatalf("fallback notice missing factual coverage message:\n%s", gotNotice)
	}
	if strings.Contains(gotNotice, "sqlite3") || strings.Contains(gotNotice, "recall(") || strings.Contains(gotNotice, "through_ord") {
		t.Fatalf("unrecoverable fallback replayed stale or invalid guidance:\n%s", gotNotice)
	}

	withCoveredView, err := restoreRequestOmissions(t.Context(), requestOmission{view: &store.CompactionView{CoveredThroughOrd: 15}}, unnumbered, unnumbered)
	testutil.FailErr(t, "fallback with covered view watermark", err)
	coveredNotice := withCoveredView[indexOfID(withCoveredView, historyCoverageNoticeID)].Content
	if !strings.Contains(coveredNotice, "[host:compacted history through ordinal 15]") || strings.Contains(coveredNotice, "sqlite3") || strings.Contains(coveredNotice, "recall(") {
		t.Fatalf("covered-view fallback lost factual watermark or leaked a query: %q", coveredNotice)
	}
}
