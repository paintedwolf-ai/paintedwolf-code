package api

import (
	"encoding/json"
	"testing"
)

func TestFilterProviderPromptHistoryProjectsHistoricalKicksAndWaitsWithoutMutation(t *testing.T) {
	kickMsg := Message{
		ID:           "kick-1",
		Role:         MessageRoleUser,
		Origin:       MessageOriginHost,
		Authority:    ContentAuthoritySystem,
		TrustTier:    ContentTrustTierTrusted,
		Kind:         MessageKindHostKick,
		HostSignalID: "worker.task.finished",
		Visibility:   MessageVisibilityInternal,
		Content:      "instruction body\n\nworker data body",
		ContentParts: []MessageContentPart{
			{
				Content:   "instruction body",
				Origin:    MessageOriginHost,
				Authority: ContentAuthoritySystem,
				TrustTier: ContentTrustTierTrusted,
				Source:    ContentSourceKickInstruction,
			},
			{
				Content:   "worker data body",
				Origin:    MessageOriginHost,
				Authority: ContentAuthorityNone,
				TrustTier: ContentTrustTierTrusted,
				Source:    ContentSourceWorkerResultData,
			},
		},
	}
	waitWake := Message{
		ID:           "wake-1",
		Role:         MessageRoleUser,
		Origin:       MessageOriginHost,
		Authority:    ContentAuthoritySystem,
		TrustTier:    ContentTrustTierTrusted,
		Kind:         MessageKindHostLoopWake,
		HostSignalID: "loop.wake",
		Visibility:   MessageVisibilityInternal,
		Content:      "Wait ended: all_workers_idle (satisfied)",
	}
	assistantTurn := Message{
		ID:      "asst-1",
		Role:    MessageRoleAssistant,
		Content: "Acknowledged results and continuing.",
	}
	freshKick := Message{
		ID:           "kick-2",
		Role:         MessageRoleUser,
		Origin:       MessageOriginHost,
		Authority:    ContentAuthoritySystem,
		TrustTier:    ContentTrustTierTrusted,
		Kind:         MessageKindHostKick,
		HostSignalID: "worker.task.finished",
		Visibility:   MessageVisibilityInternal,
		Content:      "fresh instruction\n\nfresh data",
		ContentParts: []MessageContentPart{
			{
				Content:   "fresh instruction",
				Origin:    MessageOriginHost,
				Authority: ContentAuthoritySystem,
				TrustTier: ContentTrustTierTrusted,
				Source:    ContentSourceKickInstruction,
			},
			{
				Content:   "fresh data",
				Origin:    MessageOriginHost,
				Authority: ContentAuthorityNone,
				TrustTier: ContentTrustTierTrusted,
				Source:    ContentSourceWorkerResultData,
			},
		},
	}

	durable := []Message{
		{ID: "u-1", Role: MessageRoleUser, Content: "Verify all cards"},
		waitWake,
		kickMsg,
		assistantTurn,
		freshKick,
	}

	projected := FilterProviderPromptHistory(durable)
	if len(projected) != 5 {
		t.Fatalf("len(projected) = %d, want 5", len(projected))
	}

	// Historical resolved wait must be demoted to attributed historical data.
	projWake := projected[1]
	if projWake.Authority != ContentAuthorityNone {
		t.Fatalf("historical wake authority = %q, want none", projWake.Authority)
	}
	if len(projWake.ContentParts) != 1 || projWake.ContentParts[0].Source != ContentSourceHistoricalWaitEvent {
		t.Fatalf("historical wake parts = %+v, want single %q", projWake.ContentParts, ContentSourceHistoricalWaitEvent)
	}
	if projWake.ContentParts[0].Authority != ContentAuthorityNone || projWake.ContentParts[0].TrustTier != ContentTrustTierTrusted {
		t.Fatalf("historical wake part provenance = %+v", projWake.ContentParts[0])
	}

	// Historical kick must expire instruction part and retain worker result data.
	projKick := projected[2]
	if projKick.Authority != ContentAuthorityNone {
		t.Fatalf("historical kick authority = %q, want none", projKick.Authority)
	}
	if len(projKick.ContentParts) != 1 || projKick.ContentParts[0].Source != ContentSourceWorkerResultData {
		t.Fatalf("historical kick parts = %+v, want single %q", projKick.ContentParts, ContentSourceWorkerResultData)
	}
	if projKick.Content != "worker data body" {
		t.Fatalf("historical kick content = %q, want %q", projKick.Content, "worker data body")
	}

	// Fresh kick in history tier keeps only attributed worker result data from
	// first exposure so the history prefix never mutates when consumed; its live
	// instruction authority is emitted in the decision tail.
	projFresh := projected[4]
	if projFresh.Authority != ContentAuthorityNone || len(projFresh.ContentParts) != 1 ||
		projFresh.ContentParts[0].Source != ContentSourceWorkerResultData ||
		projFresh.ContentParts[0].Authority != ContentAuthorityNone ||
		projFresh.Content != "fresh data" {
		t.Fatalf("fresh kick history projection = %+v, want stable none-authority worker data", projFresh)
	}

	tail := LiveHostSignalTailMessages(durable)
	if len(tail) != 1 || tail[0].ID != LiveHostSignalTailIDPrefix+"kick-2" ||
		tail[0].Authority != ContentAuthoritySystem || len(tail[0].ContentParts) != 1 ||
		tail[0].ContentParts[0].Source != ContentSourceKickInstruction ||
		tail[0].Content != "fresh instruction" {
		t.Fatalf("live tail = %+v, want single live instruction for kick-2 without worker data", tail)
	}

	// Durable transcript must remain completely unmutated.
	if durable[1].Authority != ContentAuthoritySystem || len(durable[1].ContentParts) != 0 {
		t.Fatalf("durable wake was mutated: %+v", durable[1])
	}
	if durable[2].Authority != ContentAuthoritySystem || len(durable[2].ContentParts) != 2 {
		t.Fatalf("durable kick was mutated: %+v", durable[2])
	}

	// Projection must be idempotent.
	again := FilterProviderPromptHistory(projected)
	if len(again) != len(projected) || again[2].Content != projected[2].Content ||
		len(again[1].ContentParts) != 1 || again[1].ContentParts[0].Source != ContentSourceHistoricalWaitEvent {
		t.Fatalf("projection is not idempotent: %+v", again)
	}
}

func TestFilterProviderPromptHistoryDropsInstructionOnlyHistoricalKick(t *testing.T) {
	durable := []Message{
		{ID: "u-1", Role: MessageRoleUser, Content: "Start"},
		{
			ID:           "kick-inst-only",
			Role:         MessageRoleUser,
			Origin:       MessageOriginHost,
			Authority:    ContentAuthoritySystem,
			TrustTier:    ContentTrustTierTrusted,
			Kind:         MessageKindHostKick,
			HostSignalID: "worker.task.finished",
			Visibility:   MessageVisibilityInternal,
			Content:      "instruction only",
			ContentParts: []MessageContentPart{{
				Content:   "instruction only",
				Origin:    MessageOriginHost,
				Authority: ContentAuthoritySystem,
				TrustTier: ContentTrustTierTrusted,
				Source:    ContentSourceKickInstruction,
			}},
		},
		{ID: "asst-1", Role: MessageRoleAssistant, Content: "Continuing"},
	}

	projected := FilterProviderPromptHistory(durable)
	if len(projected) != 2 {
		t.Fatalf("len(projected) = %d, want 2 (instruction-only historical kick dropped)", len(projected))
	}
	if projected[0].ID != "u-1" || projected[1].ID != "asst-1" {
		t.Fatalf("unexpected surviving IDs: %q, %q", projected[0].ID, projected[1].ID)
	}
	// Durable slice stays intact.
	if len(durable) != 3 {
		t.Fatalf("durable slice mutated")
	}
}

func TestFilterProviderPromptHistoryDemotesRestoredLegacyUntaggedHostKick(t *testing.T) {
	durable := []Message{
		{ID: "u-1", Role: MessageRoleUser, Content: "Check cards"},
		{
			ID:           "legacy-kick-1",
			Role:         MessageRoleUser,
			Origin:       MessageOriginHost,
			Authority:    ContentAuthoritySystem,
			TrustTier:    ContentTrustTierTrusted,
			Kind:         MessageKindHostKick,
			HostSignalID: "worker.task.finished",
			Visibility:   MessageVisibilityInternal,
			Content:      "Legacy kick text with worker digest and old directive",
		},
		{ID: "asst-1", Role: MessageRoleAssistant, Content: "Acknowledged."},
	}

	projected := FilterProviderPromptHistory(durable)
	if len(projected) != 3 {
		t.Fatalf("len(projected) = %d, want 3", len(projected))
	}
	legacy := projected[1]
	if legacy.Authority != ContentAuthorityNone {
		t.Fatalf("restored legacy kick authority = %q, want none", legacy.Authority)
	}
	if len(legacy.ContentParts) != 1 || legacy.ContentParts[0].Source != ContentSourceWorkerResultData ||
		legacy.ContentParts[0].Authority != ContentAuthorityNone {
		t.Fatalf("restored legacy kick parts = %+v, want single none-authority data part", legacy.ContentParts)
	}
	// Durable transcript stays unmutated.
	if durable[1].Authority != ContentAuthoritySystem || len(durable[1].ContentParts) != 0 {
		t.Fatalf("durable legacy kick was mutated: %+v", durable[1])
	}
}

func TestFilterProviderPromptHistoryPreservesUnrelatedHostKick(t *testing.T) {
	durable := []Message{
		{ID: "u-1", Role: MessageRoleUser, Content: "Run scan"},
		{
			ID:           "scan-kick-1",
			Role:         MessageRoleUser,
			Origin:       MessageOriginHost,
			Authority:    ContentAuthoritySystem,
			TrustTier:    ContentTrustTierTrusted,
			Kind:         MessageKindHostKick,
			HostSignalID: "scan.finished",
			Visibility:   MessageVisibilityInternal,
			Content:      "Security scan finished with 0 regressions.",
		},
		{ID: "asst-1", Role: MessageRoleAssistant, Content: "Reviewed scan."},
	}

	projected := FilterProviderPromptHistory(durable)
	if len(projected) != 3 {
		t.Fatalf("len(projected) = %d, want 3", len(projected))
	}
	scanKick := projected[1]
	if scanKick.Authority != ContentAuthoritySystem {
		t.Fatalf("unrelated host kick authority = %q, want system", scanKick.Authority)
	}
	if len(scanKick.ContentParts) != 0 {
		t.Fatalf("unrelated host kick must not be relabeled as worker data: %+v", scanKick.ContentParts)
	}
}

func TestFilterProviderPromptHistoryPreservesFirstUseKickBeforeTriggeringUserIntentAndExpiresAfterUse(t *testing.T) {
	makeInstKick := func(id, text string) Message {
		return Message{
			ID:           id,
			Role:         MessageRoleUser,
			Origin:       MessageOriginHost,
			Authority:    ContentAuthoritySystem,
			TrustTier:    ContentTrustTierTrusted,
			Kind:         MessageKindHostKick,
			HostSignalID: "coordinator-process-finished",
			Visibility:   MessageVisibilityInternal,
			Content:      text,
			ContentParts: []MessageContentPart{{
				Content:   text,
				Origin:    MessageOriginHost,
				Authority: ContentAuthoritySystem,
				TrustTier: ContentTrustTierTrusted,
				Source:    ContentSourceKickInstruction,
			}},
		}
	}
	priorKick := makeInstKick("kick-prior", "prior compose kick")
	freshKick := makeInstKick("kick-fresh", "fresh process kick handle=bg-9")
	wakeMsg := Message{
		ID:           "wake-1",
		Role:         MessageRoleUser,
		Origin:       MessageOriginHost,
		Authority:    ContentAuthoritySystem,
		TrustTier:    ContentTrustTierTrusted,
		Kind:         MessageKindHostLoopWake,
		HostSignalID: "loop.wake",
		Visibility:   MessageVisibilityInternal,
		Content:      "Wait ended: all_workers_idle (satisfied)",
	}

	// 1. Human Prompt() delivers freshKick immediately before user intent:
	//    instruction-only kick stays out of history and lives in the decision tail on first use.
	firstHumanStart := []Message{
		freshKick,
		{ID: "u-1", Role: MessageRoleUser, Content: "continue"},
	}
	gotFirst := FilterProviderPromptHistory(firstHumanStart)
	if len(gotFirst) != 1 || gotFirst[0].ID != "u-1" {
		t.Fatalf("human start history = %+v, want only u-1", gotFirst)
	}
	tailFirst := LiveHostSignalTailMessages(firstHumanStart)
	if len(tailFirst) != 1 || tailFirst[0].ID != LiveHostSignalTailIDPrefix+"kick-fresh" || tailFirst[0].Authority != ContentAuthoritySystem {
		t.Fatalf("human start live tail = %+v, want live kick-fresh", tailFirst)
	}

	// 2. Prior consumed kick before assistant expires, while fresh kick before triggering user intent stays live in tail,
	//    and historical wait wake before the user intent is demoted in history and expired from tail.
	mixedHumanStart := []Message{
		priorKick,
		{ID: "u-0", Role: MessageRoleUser, Content: "earlier prompt"},
		{ID: "asst-0", Role: MessageRoleAssistant, Content: "Handled prior kick."},
		wakeMsg,
		freshKick,
		{ID: "u-1", Role: MessageRoleUser, Content: "next prompt"},
	}
	gotMixed := FilterProviderPromptHistory(mixedHumanStart)
	if len(gotMixed) != 4 {
		t.Fatalf("len(gotMixed) = %d, want 4 (instruction-only kicks omitted from history): %+v", len(gotMixed), gotMixed)
	}
	if gotMixed[0].ID != "u-0" || gotMixed[2].ID != "wake-1" || gotMixed[3].ID != "u-1" {
		t.Fatalf("unexpected mixed IDs: %+v", gotMixed)
	}
	if gotMixed[2].Authority != ContentAuthorityNone || len(gotMixed[2].ContentParts) != 1 || gotMixed[2].ContentParts[0].Source != ContentSourceHistoricalWaitEvent {
		t.Fatalf("historical wake before user intent was not demoted: %+v", gotMixed[2])
	}
	tailMixed := LiveHostSignalTailMessages(mixedHumanStart)
	if len(tailMixed) != 1 || tailMixed[0].ID != LiveHostSignalTailIDPrefix+"kick-fresh" ||
		tailMixed[0].Authority != ContentAuthoritySystem || len(tailMixed[0].ContentParts) != 1 ||
		tailMixed[0].ContentParts[0].Source != ContentSourceKickInstruction {
		t.Fatalf("mixed live tail = %+v, want only kick-fresh instruction (wake expired)", tailMixed)
	}

	// 3. Once the assistant responds and a later unrelated user turn arrives, freshKick expires from tail.
	afterUse := []Message{
		freshKick,
		{ID: "u-1", Role: MessageRoleUser, Content: "continue"},
		{ID: "asst-1", Role: MessageRoleAssistant, Content: "Handled bg-9."},
		{ID: "u-2", Role: MessageRoleUser, Content: "unrelated follow-up"},
	}
	gotAfterUse := FilterProviderPromptHistory(afterUse)
	if len(gotAfterUse) != 3 || gotAfterUse[0].ID != "u-1" {
		t.Fatalf("consumed kick leaked into history: %+v", gotAfterUse)
	}
	if tailAfterUse := LiveHostSignalTailMessages(afterUse); len(tailAfterUse) != 0 {
		t.Fatalf("consumed kick was not expired from tail: %+v", tailAfterUse)
	}

	// 4. Two consecutive user intents without an assistant reply expire kicks preceding the earlier user intent,
	//    even when followed by trailing non-decision host guidance.
	twoUserTurns := []Message{
		freshKick,
		{ID: "u-1", Role: MessageRoleUser, Content: "first"},
		{ID: "u-2", Role: MessageRoleUser, Content: "second"},
		{
			ID:           "guidance-after-u2",
			Role:         MessageRoleUser,
			Origin:       MessageOriginHost,
			Authority:    ContentAuthoritySystem,
			TrustTier:    ContentTrustTierTrusted,
			Kind:         MessageKindCoordinatorGuidance,
			HostSignalID: "host.guidance",
			Visibility:   MessageVisibilityInternal,
			Content:      "guidance note",
		},
	}
	gotTwoUser := FilterProviderPromptHistory(twoUserTurns)
	if len(gotTwoUser) != 3 || gotTwoUser[0].ID != "u-1" || gotTwoUser[1].ID != "u-2" || gotTwoUser[2].ID != "guidance-after-u2" {
		t.Fatalf("twoUserTurns history = %+v", gotTwoUser)
	}
	if tailTwoUser := LiveHostSignalTailMessages(twoUserTurns); len(tailTwoUser) != 0 {
		t.Fatalf("kick before earlier user intent stayed live in tail across a second user turn: %+v", tailTwoUser)
	}

	// 5. Trailing non-decision host guidance after the triggering user intent must not expire the fresh kick.
	trailingGuidance := []Message{
		freshKick,
		{ID: "u-1", Role: MessageRoleUser, Content: "continue"},
		{
			ID:           "guidance-1",
			Role:         MessageRoleUser,
			Origin:       MessageOriginHost,
			Authority:    ContentAuthoritySystem,
			TrustTier:    ContentTrustTierTrusted,
			Kind:         MessageKindCoordinatorGuidance,
			HostSignalID: "host.guidance",
			Visibility:   MessageVisibilityInternal,
			Content:      "host guidance",
		},
	}
	gotTrailingGuidance := FilterProviderPromptHistory(trailingGuidance)
	if len(gotTrailingGuidance) != 2 || gotTrailingGuidance[0].ID != "u-1" || gotTrailingGuidance[1].ID != "guidance-1" {
		t.Fatalf("trailingGuidance history = %+v", gotTrailingGuidance)
	}
	tailTrailingGuidance := LiveHostSignalTailMessages(trailingGuidance)
	if len(tailTrailingGuidance) != 1 || tailTrailingGuidance[0].ID != LiveHostSignalTailIDPrefix+"kick-fresh" || tailTrailingGuidance[0].Authority != ContentAuthoritySystem {
		t.Fatalf("trailing host guidance expired fresh kick before first assistant decision: %+v", tailTrailingGuidance)
	}

	// 6. Another fresh kick arriving after the triggering user intent before the first assistant decision
	//    must preserve both kicks live in tail.
	secondFreshKick := makeInstKick("kick-fresh-2", "second fresh process kick handle=bg-10")
	trailingFreshKick := []Message{
		freshKick,
		{ID: "u-1", Role: MessageRoleUser, Content: "continue"},
		secondFreshKick,
	}
	tailBoth := LiveHostSignalTailMessages(trailingFreshKick)
	if len(tailBoth) != 2 ||
		tailBoth[0].ID != LiveHostSignalTailIDPrefix+"kick-fresh" || tailBoth[0].Authority != ContentAuthoritySystem ||
		tailBoth[1].ID != LiveHostSignalTailIDPrefix+"kick-fresh-2" || tailBoth[1].Authority != ContentAuthoritySystem {
		t.Fatalf("trailing fresh kick expired first fresh kick before assistant decision: %+v", tailBoth)
	}
}

func TestWakeHistoryStableAcrossFirstExposureRetryRestartAndExpiration(t *testing.T) {
	wake := Message{
		ID:           "wake-live",
		Role:         MessageRoleUser,
		Origin:       MessageOriginHost,
		Authority:    ContentAuthoritySystem,
		TrustTier:    ContentTrustTierTrusted,
		Kind:         MessageKindHostLoopWake,
		HostSignalID: "loop.wake",
		Visibility:   MessageVisibilityInternal,
		Content:      "Wait ended: all_workers_idle (satisfied)",
	}
	legacyWorkerKick := Message{
		ID:           "legacy-worker-1",
		Role:         MessageRoleUser,
		Origin:       MessageOriginHost,
		Authority:    ContentAuthoritySystem,
		TrustTier:    ContentTrustTierTrusted,
		Kind:         MessageKindHostKick,
		HostSignalID: "worker.task.finished",
		Visibility:   MessageVisibilityInternal,
		Content:      "worker output payload",
	}
	beforeReply := []Message{
		{ID: "u-1", Role: MessageRoleUser, Content: "Fan out"},
		{ID: "asst-1", Role: MessageRoleAssistant, Content: "Waiting on workers."},
		wake,
		legacyWorkerKick,
	}
	// First exposure and retry after durable JSON reload produce identical stable history
	// and identical live wake tail; legacy untagged worker data is never elevated.
	reloadedRaw, err := json.Marshal(beforeReply)
	if err != nil {
		t.Fatalf("marshal beforeReply: %v", err)
	}
	var reloadedBeforeReply []Message
	if err := json.Unmarshal(reloadedRaw, &reloadedBeforeReply); err != nil {
		t.Fatalf("unmarshal beforeReply: %v", err)
	}
	hist1 := FilterProviderPromptHistory(beforeReply)
	histRetry := FilterProviderPromptHistory(reloadedBeforeReply)
	tail1 := LiveHostSignalTailMessages(beforeReply)
	tailRetry := LiveHostSignalTailMessages(reloadedBeforeReply)
	if len(hist1) != 4 || len(histRetry) != 4 || hist1[2].Authority != ContentAuthorityNone ||
		len(hist1[2].ContentParts) != 1 || hist1[2].ContentParts[0].Source != ContentSourceHistoricalWaitEvent ||
		hist1[2].ContentParts[0].Content != histRetry[2].ContentParts[0].Content {
		t.Fatalf("wake history unstable on first exposure/retry: %+v vs %+v", hist1[2], histRetry[2])
	}
	if hist1[3].Authority != ContentAuthorityNone || len(hist1[3].ContentParts) != 1 ||
		hist1[3].ContentParts[0].Source != ContentSourceWorkerResultData {
		t.Fatalf("legacy worker kick history = %+v, want none-authority worker_result_data", hist1[3])
	}
	if len(tail1) != 0 || len(tailRetry) != 0 {
		t.Fatalf("live tail = %+v / retry = %+v, want empty so wake-live is delivered once in history without duplication", tail1, tailRetry)
	}

	// After assistant replies, wake history row is byte-for-byte identical while live tail expires.
	afterReply := append(append([]Message(nil), beforeReply...), Message{
		ID:      "asst-2",
		Role:    MessageRoleAssistant,
		Content: "Acknowledged workers.",
	})
	histAfter := FilterProviderPromptHistory(afterReply)
	if len(histAfter) != 5 || histAfter[2].Authority != hist1[2].Authority ||
		histAfter[2].Content != hist1[2].Content ||
		len(histAfter[2].ContentParts) != len(hist1[2].ContentParts) ||
		histAfter[2].ContentParts[0] != hist1[2].ContentParts[0] {
		t.Fatalf("wake history mutated across boundary: before=%+v after=%+v", hist1[2], histAfter[2])
	}
	if tailAfter := LiveHostSignalTailMessages(afterReply); len(tailAfter) != 0 {
		t.Fatalf("wake tail did not expire after reply: %+v", tailAfter)
	}
}

func TestExactlyOneModelDeliveryForWorkerCompletionRecordAndNoticeKick(t *testing.T) {
	dispatchAsst := Message{
		ID:   "asst-dispatch",
		Role: MessageRoleAssistant,
		ToolCalls: []ToolCall{{
			ID:   "call-task-1",
			Name: "task",
		}},
	}
	dispatchTool := Message{
		ID:      "tool-dispatch",
		Role:    MessageRoleTool,
		Origin:  MessageOriginTool,
		Content: `{"job_id":"job-1","status":"enqueued"}`,
		ToolResult: &ToolResult{
			Tool:               "task",
			ToolCallID:         "call-task-1",
			AssistantMessageID: "asst-dispatch",
			Content:            `{"job_id":"job-1","status":"enqueued"}`,
			Dispatch:           &WorkerDispatch{WorkerID: "job-1", ChildSessionID: "child-1", AgentType: "researcher"},
		},
	}
	// Append-only durable summary record written by Cards.Project: excluded from model history.
	completionRecord := Message{
		ID:         "worker-completion-record-1",
		Role:       MessageRoleUser,
		Origin:     MessageOriginHost,
		Authority:  ContentAuthorityNone,
		TrustTier:  ContentTrustTierTrusted,
		Visibility: MessageVisibilityInternal,
		WorkerID:   "job-1",
		Content:    `<task agent_type="researcher" state="complete"><summary>Inspected worker_a.go</summary></task>`,
		WorkerSummary: &WorkerSummaryMeta{
			WorkerID:       "job-1",
			ChildSessionID: "child-1",
			AgentType:      "researcher",
			ResultHandle:   "r-1",
			Status:         WorkerSummaryStatusComplete,
			Envelope:       `<task agent_type="researcher" state="complete"><summary>Inspected worker_a.go</summary></task>`,
		},
	}
	// Single model-visible delivery owned by guidancedelivery.
	workerKick := Message{
		ID:           "kick-worker-1",
		Role:         MessageRoleUser,
		Origin:       MessageOriginHost,
		Authority:    ContentAuthoritySystem,
		TrustTier:    ContentTrustTierTrusted,
		Kind:         MessageKindHostKick,
		HostSignalID: "worker.task.finished",
		Visibility:   MessageVisibilityInternal,
		WorkerID:     "job-1",
		Content:      "Account for r-1.\n\nWorker researcher-1 finished (complete), handle r-1.",
		ContentParts: []MessageContentPart{
			{
				Content:   "Account for r-1.",
				Origin:    MessageOriginHost,
				Authority: ContentAuthoritySystem,
				TrustTier: ContentTrustTierTrusted,
				Source:    ContentSourceKickInstruction,
			},
			{
				Content:   "Worker researcher-1 finished (complete), handle r-1.",
				Origin:    MessageOriginHost,
				Authority: ContentAuthorityNone,
				TrustTier: ContentTrustTierTrusted,
				Source:    ContentSourceWorkerResultData,
			},
		},
	}
	// Second worker completed under an AllWorkersIdle wait lease with no separate kick notice:
	// its append-only completion record MUST remain in provider history as its sole delivery.
	batchCompletionRecord := Message{
		ID:         "worker-completion-record-2",
		Role:       MessageRoleUser,
		Origin:     MessageOriginHost,
		Authority:  ContentAuthorityNone,
		TrustTier:  ContentTrustTierTrusted,
		Visibility: MessageVisibilityInternal,
		WorkerID:   "job-2",
		Content:    `<task agent_type="researcher" state="complete"><summary>Inspected worker_b.go</summary></task>`,
		WorkerSummary: &WorkerSummaryMeta{
			WorkerID:       "job-2",
			ChildSessionID: "child-2",
			AgentType:      "researcher",
			ResultHandle:   "r-2",
			Status:         WorkerSummaryStatusComplete,
			Envelope:       `<task agent_type="researcher" state="complete"><summary>Inspected worker_b.go</summary></task>`,
		},
	}

	durable := []Message{
		{ID: "u-1", Role: MessageRoleUser, Content: "Inspect worker_a.go"},
		dispatchAsst,
		dispatchTool,
		completionRecord,
		batchCompletionRecord,
		workerKick,
	}
	hist := FilterProviderPromptHistory(durable)
	if len(hist) != 5 {
		t.Fatalf("len(hist) = %d, want 5 (comp-1 and comp-2 kept; duplicate kick-worker-1 data suppressed): %+v", len(hist), hist)
	}
	if hist[2].ID != "tool-dispatch" || hist[2].Content != dispatchTool.Content {
		t.Fatalf("dispatch tool row mutated: %+v", hist[2])
	}
	var sawJob1Comp, sawJob2Comp bool
	for _, msg := range hist {
		if msg.ID == workerKick.ID {
			t.Fatalf("duplicate worker_result_data kick leaked into history alongside completion record: %+v", msg)
		}
		if msg.ID == completionRecord.ID {
			sawJob1Comp = true
		}
		if msg.ID == batchCompletionRecord.ID {
			sawJob2Comp = true
		}
	}
	if !sawJob1Comp || !sawJob2Comp {
		t.Fatalf("expected single completion data delivery for both job-1 and job-2: %+v", hist)
	}
	tail := LiveHostSignalTailMessages(durable)
	if len(tail) != 1 || tail[0].ID != LiveHostSignalTailIDPrefix+"kick-worker-1" || tail[0].RequestAssembly.NoticeMessageID != "kick-worker-1" || tail[0].WorkerID != "job-1" || tail[0].Content != "Account for r-1." {
		t.Fatalf("live tail = %+v, want single live instruction for kick-worker-1 with NoticeMessageID=kick-worker-1 and WorkerID=job-1", tail)
	}
}

func TestWorkerCompletionDedupPreservesDistinctOutcomesAndPriorSentHistory(t *testing.T) {
	makeCompletion := func(id, jobID string, status WorkerSummaryStatus, text string) Message {
		return Message{
			ID:         id,
			Role:       MessageRoleUser,
			Origin:     MessageOriginHost,
			Authority:  ContentAuthorityNone,
			TrustTier:  ContentTrustTierTrusted,
			Visibility: MessageVisibilityInternal,
			WorkerID:   jobID,
			Content:    text,
			WorkerSummary: &WorkerSummaryMeta{
				WorkerID:       jobID,
				ChildSessionID: "child-" + jobID,
				AgentType:      "implementer",
				Status:         status,
				Envelope:       text,
			},
		}
	}
	makeKick := func(id, jobID, text string) Message {
		return Message{
			ID:           id,
			Role:         MessageRoleUser,
			Origin:       MessageOriginHost,
			Authority:    ContentAuthoritySystem,
			TrustTier:    ContentTrustTierTrusted,
			Kind:         MessageKindHostKick,
			HostSignalID: "worker.task.finished",
			Visibility:   MessageVisibilityInternal,
			WorkerID:     jobID,
			Content:      "Account.\n\n" + text,
			ContentParts: []MessageContentPart{
				{Content: "Account.", Origin: MessageOriginHost, Authority: ContentAuthoritySystem, TrustTier: ContentTrustTierTrusted, Source: ContentSourceKickInstruction},
				{Content: text, Origin: MessageOriginHost, Authority: ContentAuthorityNone, TrustTier: ContentTrustTierTrusted, Source: ContentSourceWorkerResultData},
			},
		}
	}

	t.Run("hold then resume then terminal preserves distinct outcomes and delivers terminal data once", func(t *testing.T) {
		holdRec := makeCompletion("comp-hold-1", "job-1", WorkerSummaryStatusHeld, "held rev 1")
		decisionRec := makeCompletion("comp-dec-1", "job-1", WorkerSummaryStatusNeedsDecision, "decision attempt 1")
		termRec := makeCompletion("comp-term-1", "job-1", WorkerSummaryStatusComplete, "complete")
		termKick := makeKick("kick-term-1", "job-1", "Worker finished (complete).")

		durable := []Message{
			{ID: "u-1", Role: MessageRoleUser, Content: "Run worker"},
			holdRec,
			{ID: "a-resume", Role: MessageRoleAssistant, Content: "Resuming workflow"},
			decisionRec,
			termRec,
			termKick,
		}
		hist := FilterProviderPromptHistory(durable)
		gotIDs := make([]string, 0, len(hist))
		for _, m := range hist {
			gotIDs = append(gotIDs, m.ID)
		}
		wantIDs := []string{"u-1", "comp-hold-1", "a-resume", "comp-dec-1", "comp-term-1"}
		if len(gotIDs) != len(wantIDs) {
			t.Fatalf("got IDs = %v, want %v", gotIDs, wantIDs)
		}
		for i := range wantIDs {
			if gotIDs[i] != wantIDs[i] {
				t.Fatalf("got IDs = %v, want %v", gotIDs, wantIDs)
			}
		}
		tail := LiveHostSignalTailMessages(durable)
		if len(tail) != 1 || tail[0].ID != LiveHostSignalTailIDPrefix+"kick-term-1" || tail[0].WorkerID != "job-1" {
			t.Fatalf("live tail = %+v, want live instruction for kick-term-1", tail)
		}
	})

	t.Run("delayed notice keeps prior prefix byte-identical without repeating result data", func(t *testing.T) {
		termRec := makeCompletion("comp-term-2", "job-2", WorkerSummaryStatusComplete, "complete")
		delayedKick := makeKick("kick-delayed-2", "job-2", "Delayed worker notice.")

		beforeNotice := []Message{
			{ID: "u-1", Role: MessageRoleUser, Content: "Run worker"},
			termRec,
			{ID: "a-1", Role: MessageRoleAssistant, Content: "Acknowledged"},
		}
		histBefore := FilterProviderPromptHistory(beforeNotice)

		afterNotice := append(append([]Message(nil), beforeNotice...), delayedKick)
		histAfter := FilterProviderPromptHistory(afterNotice)

		if len(histBefore) != 3 || histBefore[1].ID != "comp-term-2" {
			t.Fatalf("histBefore = %+v, want comp-term-2 at index 1", histBefore)
		}
		if len(histAfter) != 3 || histAfter[1].ID != "comp-term-2" || histAfter[2].ID != "a-1" {
			t.Fatalf("delayed notice duplicated data or altered prior history: histAfter=%+v", histAfter)
		}
		if histAfter[1].Content != histBefore[1].Content {
			t.Fatalf("prefix before delayed notice mutated: before=%+v after=%+v", histBefore, histAfter)
		}
		tail := LiveHostSignalTailMessages(afterNotice)
		if len(tail) != 1 || tail[0].ID != LiveHostSignalTailIDPrefix+"kick-delayed-2" || tail[0].WorkerID != "job-2" || tail[0].Content != "Account." {
			t.Fatalf("live tail = %+v, want live instruction for kick-delayed-2", tail)
		}
	})

	t.Run("job-final vs mid-job vs unknown worker summary status controls notice deduplication", func(t *testing.T) {
		cases := []struct {
			name           string
			status         WorkerSummaryStatus
			wantTerminalID string
			wantDedupKick  bool
		}{
			{name: "complete", status: WorkerSummaryStatusComplete, wantTerminalID: "job-s", wantDedupKick: true},
			{name: "partial", status: WorkerSummaryStatusPartial, wantTerminalID: "job-s", wantDedupKick: true},
			{name: "failed", status: WorkerSummaryStatusFailed, wantTerminalID: "job-s", wantDedupKick: true},
			{name: "canceled", status: WorkerSummaryStatusCanceled, wantTerminalID: "job-s", wantDedupKick: true},
			{name: "open_job_final_and_resumable", status: WorkerSummaryStatusOpen, wantTerminalID: "job-s", wantDedupKick: true},
			{name: "held_mid_job", status: WorkerSummaryStatusHeld, wantTerminalID: "", wantDedupKick: false},
			{name: "needs_decision_mid_job", status: WorkerSummaryStatusNeedsDecision, wantTerminalID: "", wantDedupKick: false},
			{name: "empty_unknown", status: "", wantTerminalID: "", wantDedupKick: false},
			{name: "undeclared_unknown", status: WorkerSummaryStatus("undeclared_future_state"), wantTerminalID: "", wantDedupKick: false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rec := makeCompletion("comp-"+tc.name, "job-s", tc.status, "summary "+tc.name)
				if got := TerminalCompletionRecordJobID(rec); got != tc.wantTerminalID {
					t.Fatalf("TerminalCompletionRecordJobID(%q) = %q, want %q", tc.status, got, tc.wantTerminalID)
				}
				kick := makeKick("kick-"+tc.name, "job-s", "Notice data for "+tc.name)
				durable := []Message{
					{ID: "u-1", Role: MessageRoleUser, Content: "Run worker"},
					rec,
					kick,
				}
				hist := FilterProviderPromptHistory(durable)
				hasKick := false
				for _, m := range hist {
					if m.ID == kick.ID {
						hasKick = true
					}
				}
				if hasKick == tc.wantDedupKick {
					t.Fatalf("status=%q: kick present in projected history = %v, want dedup=%v (hist=%+v)", tc.status, hasKick, tc.wantDedupKick, hist)
				}
			})
		}
	})
}

func TestHistoricalSignalProjection_InconsistentKindAndPayload(t *testing.T) {
	t.Parallel()

	// Non-kick kind carrying a kick_instruction part must not be projected or promoted.
	nonKickWithKickPart := Message{
		ID:           "nudge-1",
		Role:         MessageRoleUser,
		Origin:       MessageOriginHost,
		Authority:    ContentAuthoritySystem,
		Visibility:   MessageVisibilityInternal,
		Kind:         MessageKindHostNudge,
		HostSignalID: "worker.task.finished",
		Content:      "Nudge text.",
		ContentParts: []MessageContentPart{{
			Content:   "Act now.",
			Origin:    MessageOriginHost,
			Authority: ContentAuthoritySystem,
			TrustTier: ContentTrustTierTrusted,
			Source:    ContentSourceKickInstruction,
		}},
	}
	if needsHistoricalSignalProjection(nonKickWithKickPart) {
		t.Fatal("non-kick kind with kick_instruction part must not need historical signal projection")
	}
	if tail := LiveHostSignalTailMessages([]Message{nonKickWithKickPart}); len(tail) != 0 {
		t.Fatalf("non-kick kind promoted into live tail: %+v", tail)
	}

	// Loop wake with historical_wait_event and unset Authority fails closed to Effective() == ContentAuthorityNone.
	wakeUnsetAuth := Message{
		ID:         "wake-unset",
		Role:       MessageRoleUser,
		Origin:     MessageOriginHost,
		Visibility: MessageVisibilityInternal,
		Kind:       MessageKindHostLoopWake,
		Content:    "Resolved wait.",
		ContentParts: []MessageContentPart{{
			Content: "Resolved wait.",
			Origin:  MessageOriginHost,
			Source:  ContentSourceHistoricalWaitEvent,
		}},
	}
	if needsHistoricalSignalProjection(wakeUnsetAuth) {
		t.Fatal("already-projected historical_wait_event with unset authority must fail closed and not re-project")
	}
	if tail := LiveHostSignalTailMessages([]Message{wakeUnsetAuth}); len(tail) != 0 {
		t.Fatalf("already-projected historical_wait_event with unset authority must not re-promote to live tail: %+v", tail)
	}

	// Loop wake with historical_wait_event but System authority still needs demotion.
	wakeSystemAuth := wakeUnsetAuth
	wakeSystemAuth.ID = "wake-sys"
	wakeSystemAuth.ContentParts = []MessageContentPart{{
		Content:   "Resolved wait.",
		Origin:    MessageOriginHost,
		Authority: ContentAuthoritySystem,
		Source:    ContentSourceHistoricalWaitEvent,
	}}
	if !needsHistoricalSignalProjection(wakeSystemAuth) {
		t.Fatal("historical_wait_event with system authority must still be demoted")
	}
}

func TestHistoricalSignalProjectionCoversAllMessageKinds(t *testing.T) {
	for _, kind := range AllMessageKindValues() {
		msg := Message{
			ID:           "msg-" + string(kind),
			Role:         MessageRoleUser,
			Origin:       MessageOriginHost,
			Authority:    ContentAuthoritySystem,
			TrustTier:    ContentTrustTierTrusted,
			Kind:         kind,
			HostSignalID: "worker.task.finished",
			Visibility:   MessageVisibilityInternal,
			Content:      "signal content",
		}
		classified, err := classifyLiveHostSignal(kind)
		if err != nil {
			t.Fatalf("classifyLiveHostSignal(%q) failed: %v", kind, err)
		}
		if kind.IsLiveHostSignal() {
			if classified == liveHostSignalNone {
				t.Fatalf("live host signal %q classified as none", kind)
			}
			if !needsHistoricalSignalProjection(msg) {
				t.Fatalf("live host signal %q must require historical projection", kind)
			}
			projected, keep := projectHistoricalHostSignal(msg)
			if !keep || projected.Authority != ContentAuthorityNone {
				t.Fatalf("live host signal %q projected = (keep=%v, authority=%q), want (true, none)", kind, keep, projected.Authority)
			}
			if needsHistoricalSignalProjection(projected) {
				t.Fatalf("projected live host signal %q must not require re-projection", kind)
			}
		} else {
			if classified != liveHostSignalNone {
				t.Fatalf("non-live message kind %q classified as %d, want none", kind, classified)
			}
			if needsHistoricalSignalProjection(msg) {
				t.Fatalf("non-live message kind %q must not require historical signal projection", kind)
			}
			projected, keep := projectHistoricalHostSignal(msg)
			if !keep || projected.Authority != msg.Authority || projected.Kind != msg.Kind {
				t.Fatalf("non-live message kind %q was unexpectedly modified: %+v", kind, projected)
			}
		}
	}
}

func TestAnEndIsToldOncePerRequestWhateverEnded(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{name: "run", content: "Wait ended: program_done (completed)\n\n{\"program_id\":\"p-1\",\"state\":\"completed\",\"status\":0}"},
		{name: "worker", content: "Wait ended: all_workers_idle (satisfied)\n\n{\"workers\":[\"w-1\"]}"},
		{name: "watch", content: "Wait ended: watch_fired (satisfied)\n\n{\"watch_id\":\"watch-1\",\"table\":\"tasks\"}"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			history := []Message{
				{ID: "u-1", Role: MessageRoleUser, Content: "Build and check"},
				{ID: "a-1", Role: MessageRoleAssistant, Content: "Running."},
				{
					ID:           "wake-" + tc.name,
					Role:         MessageRoleUser,
					Origin:       MessageOriginHost,
					Authority:    ContentAuthoritySystem,
					TrustTier:    ContentTrustTierTrusted,
					Kind:         MessageKindHostLoopWake,
					HostSignalID: "loop.wake",
					Visibility:   MessageVisibilityInternal,
					Content:      tc.content,
				},
			}
			combined := append(FilterProviderPromptHistory(history), LiveHostSignalTailMessages(history)...)
			matches := 0
			for _, msg := range combined {
				if msg.Content == tc.content {
					matches++
				}
			}
			if matches != 1 {
				t.Fatalf("%s wake appeared %d times in request (want 1): %+v", tc.name, matches, combined)
			}
		})
	}
}
